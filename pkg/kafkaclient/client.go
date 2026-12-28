// Copyright © 2019 Cisco Systems, Inc. and/or its affiliates
// Copyright 2025 Adobe. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kafkaclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
)

var log = logf.Log.WithName("kafka_util")

const clientID = "koperator"

const (
	kafkaStartupTimeout = 5 * time.Second
	// kafkaSecondTryDelay is how long the first connection has to answer before a second one starts next to it.
	kafkaSecondTryDelay    = 2 * time.Second
	kafkaTopicWriteTimeout = 3 * time.Second
)

type Broker struct {
	ID   int32
	Addr string
}

// KafkaClient is the interface for Kafka administration.
type KafkaClient interface {
	NumBrokers() int
	ListTopics() (map[string]TopicDetail, error)
	CreateTopic(*CreateTopicOptions) error
	EnsurePartitionCount(string, int32) (bool, error)
	EnsureTopicConfig(string, map[string]*string) error
	DeleteTopic(string, bool) error
	GetTopic(context.Context, string) (*TopicDetail, error)
	DescribeTopic(string) (*TopicMetadata, error)
	CreateUserACLs(v1alpha1.KafkaAccessType, v1alpha1.KafkaPatternType, string, string) error
	ListUserACLs() ([]ACL, error)
	DeleteUserACLs([]string) error

	Brokers() map[int32]string
	DescribeCluster() ([]Broker, int32, error)
	// ActiveController returns the ID of the active controller. The controller of DescribeCluster is any broker in a KRaft
	// cluster, which forwards requests.
	ActiveController(kRaft bool) (int32, error)
	// UnregisterBroker makes a KRaft cluster forget a broker. Kafka does not check that the broker is gone.
	UnregisterBroker(brokerID int32) error

	// ReplicaHealth returns both sets of broker IDs from the same validated metadata snapshot.
	ReplicaHealth() (offline, outOfSync []int32, err error)
	// PartitionHealth counts the partitions without a leader and lists the brokers.
	PartitionHealth() (leaderless int, brokers []int32, err error)
	// LiveBrokers, ReplicaAssignments and LogDirs tell whether brokers and disks still hold data.
	LiveBrokers(ctx context.Context) ([]int32, error)
	ReplicaAssignments(ctx context.Context, from int32) (ReplicaAssignments, error)
	LogDirs(brokerID int32) (map[string]LogDir, error)

	AlterPerBrokerConfig(int32, map[string]*string, bool) error
	DescribePerBrokerConfig(int32, []string) ([]ConfigEntry, error)

	AlterClusterWideConfig(map[string]*string, bool) error
	DescribeClusterWideConfig() ([]ConfigEntry, error)
	// IsELREnabled reports whether the eligible leader replicas feature of Kafka 4 is on.
	IsELREnabled() (bool, error)

	Open(context.Context) error
	Close() error
}

type kafkaClient struct {
	opts         *KafkaConfig
	admin        *kadm.Client
	client       *kgo.Client
	timeout      time.Duration
	brokers      []Broker
	controllerID atomic.Int32
}

func New(opts *KafkaConfig) KafkaClient {
	timeout := opts.OperationTimeout
	if timeout <= 0 {
		timeout = kafkaDefaultTimeout
	}
	return &kafkaClient{
		opts:    opts,
		timeout: time.Duration(timeout) * time.Second,
	}
}

func (k *kafkaClient) Open(ctx context.Context) error {
	return k.open(ctx)
}

func (k *kafkaClient) open(ctx context.Context, extraOpts ...kgo.Opt) error {
	opts := []kgo.Opt{
		kgo.SeedBrokers(k.opts.BrokerURI), kgo.ClientID(clientID),
		kgo.RequestTimeoutOverhead(min(k.timeout, 15*time.Minute)),
	}
	switch {
	case k.opts.UseSSL && k.opts.TLSConfig == nil:
		opts = append(opts, kgo.DialTLS())
	case k.opts.UseSSL:
		opts = append(opts, kgo.DialTLSConfig(k.opts.TLSConfig))
	}
	ctx, cancel := context.WithTimeout(ctx, min(k.timeout, kafkaStartupTimeout))
	defer cancel()
	conn, metadata, err := k.connect(ctx, append(opts, extraOpts...))
	if err != nil {
		return err
	}
	admin := kadm.NewClient(conn)
	// Give the broker time to reply before the client deadline expires.
	replyBudget := min(time.Second, k.timeout/2)
	admin.SetTimeoutMillis(int32(min(kafkaTopicWriteTimeout, k.timeout-replyBudget).Milliseconds()))
	_ = k.Close()
	k.client, k.admin, k.brokers = conn, admin, clusterBrokers(metadata)
	k.controllerID.Store(metadata.ControllerID)
	return nil
}

// connect returns the first connection that answers. A frozen broker accepts a connection but never answers, and a new
// connection can reach another broker. The first one goes on, because a busy broker can need longer.
func (k *kafkaClient) connect(ctx context.Context, opts []kgo.Opt) (*kgo.Client, *kmsg.MetadataResponse, error) {
	type result struct {
		conn     *kgo.Client
		metadata *kmsg.MetadataResponse
		err      error
	}
	results := make(chan result, 2)
	try := func() {
		conn, metadata, err := k.tryConnection(ctx, opts)
		results <- result{conn, metadata, err}
	}
	go try()
	secondTry := time.After(kafkaSecondTryDelay)
	for running := 1; ; {
		select {
		case <-secondTry:
			running++
			go try()
		case r := <-results:
			running--
			if r.err != nil && running > 0 {
				continue
			}
			if running > 0 {
				go func() {
					if unused := <-results; unused.err == nil {
						unused.conn.Close()
					}
				}()
			}
			return r.conn, r.metadata, r.err
		}
	}
}

// tryConnection opens a connection and checks that the advertised controller answers.
func (k *kafkaClient) tryConnection(ctx context.Context, opts []kgo.Opt) (*kgo.Client, *kmsg.MetadataResponse, error) {
	conn, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, nil, errorfactory.New(errorfactory.BrokersUnreachable{}, err, fmt.Sprintf("could not connect to kafka brokers: %s", k.opts.BrokerURI))
	}
	metadata, err := brokerMetadataRequest().RequestWith(ctx, conn)
	if err != nil {
		conn.Close()
		return nil, nil, errorfactory.New(errorfactory.BrokersUnreachable{}, err, fmt.Sprintf("could not connect to kafka brokers: %s", k.opts.BrokerURI))
	}
	metadata, err = readControllerMetadata(ctx, conn, metadata)
	if isBrokerConnectionError(err) {
		// A controller can restart after discovery. Rediscover once in the same startup budget.
		metadata, err = brokerMetadataRequest().RequestWith(ctx, conn)
		if err == nil {
			metadata, err = readControllerMetadata(ctx, conn, metadata)
		}
	}
	if err != nil {
		conn.Close()
		return nil, nil, errorfactory.New(errorfactory.BrokersNotReady{}, err, "could not describe kafka cluster")
	}
	return conn, metadata, nil
}

func (k *kafkaClient) Close() error {
	if k.client != nil {
		k.client.Close()
	}
	return nil
}

// NewFromCluster includes connection setup in the caller's context.
func NewFromCluster(ctx context.Context, k8sclient client.Client, cluster *v1beta1.KafkaCluster) (KafkaClient, func(), error) {
	opts, err := ClusterConfig(ctx, k8sclient, cluster)
	if err != nil {
		return nil, nil, err
	}
	client := New(opts)
	err = client.Open(ctx)
	close := func() {
		if err := client.Close(); err != nil {
			log.Error(err, "Error closing Kafka client")
		} else {
			log.V(1).Info("Kafka client closed cleanly")
		}
	}
	return client, close, err
}

func (k *kafkaClient) Brokers() map[int32]string {
	out := make(map[int32]string, len(k.brokers))
	for _, broker := range k.brokers {
		out[broker.ID] = broker.Addr
	}
	return out
}

func (k *kafkaClient) NumBrokers() int {
	return len(k.brokers)
}

func (k *kafkaClient) DescribeCluster() ([]Broker, int32, error) {
	ctx, cancel := k.requestContext()
	defer cancel()
	meta, err := brokerMetadataRequest().RequestWith(ctx, k.client)
	if err != nil {
		return nil, -1, err
	}
	return clusterBrokers(meta), meta.ControllerID, nil
}

func (k *kafkaClient) ActiveController(kRaft bool) (int32, error) {
	if !kRaft {
		return k.controllerID.Load(), nil
	}
	// Nobody depends on the answer, so do not wait long for it.
	ctx, cancel := context.WithTimeout(context.Background(), min(k.timeout, kafkaStartupTimeout))
	defer cancel()
	// The same request as describeMetadataQuorum of the Kafka admin client. Kafka accepts only this topic.
	req := kmsg.NewPtrDescribeQuorumRequest()
	req.Topics = []kmsg.DescribeQuorumRequestTopic{{Topic: "__cluster_metadata",
		Partitions: []kmsg.DescribeQuorumRequestTopicPartition{{Partition: 0}}}}
	response, err := req.RequestWith(ctx, k.client)
	if err != nil {
		return -1, err
	}
	if err := kerr.ErrorForCode(response.ErrorCode); err != nil {
		return -1, err
	}
	if len(response.Topics) != 1 || len(response.Topics[0].Partitions) != 1 {
		return -1, errors.New("the answer does not describe the quorum")
	}
	quorum := response.Topics[0].Partitions[0]
	return quorum.LeaderID, kerr.ErrorForCode(quorum.ErrorCode)
}

func (k *kafkaClient) UnregisterBroker(brokerID int32) error {
	ctx, cancel := k.requestContext()
	defer cancel()
	req := kmsg.NewPtrUnregisterBrokerRequest()
	req.BrokerID = brokerID
	response, err := req.RequestWith(ctx, k.client)
	if err != nil {
		return err
	}
	// It is not registered after an earlier call, or if it is only a controller.
	if err := kerr.ErrorForCode(response.ErrorCode); err != nil && !errors.Is(err, kerr.BrokerIDNotRegistered) {
		return err
	}
	return nil
}

func brokerMetadataRequest() *kmsg.MetadataRequest {
	req := kmsg.NewPtrMetadataRequest()
	req.Topics = []kmsg.MetadataRequestTopic{}
	return req
}

func (k *kafkaClient) fetchMetadataWithBroker(ctx context.Context, req *kmsg.MetadataRequest) (*kmsg.MetadataResponse, *kgo.Broker, error) {
	// franz-go returns one shard for a metadata request, even on failure.
	shard := k.client.RequestSharded(ctx, req)[0]
	if shard.Err != nil {
		return nil, nil, shard.Err
	}
	return shard.Resp.(*kmsg.MetadataResponse), k.client.Broker(int(shard.Meta.NodeID)), nil
}

func isBrokerConnectionError(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || isBrokerDialError(err)
}

func isBrokerDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

func readControllerMetadata(ctx context.Context, conn *kgo.Client, metadata *kmsg.MetadataResponse) (*kmsg.MetadataResponse, error) {
	id, err := metadataController(metadata)
	if err != nil {
		return nil, err
	}
	metadata, err = brokerMetadataRequest().RequestWith(ctx, conn.Broker(int(id)))
	if err != nil {
		return nil, err
	}
	_, err = metadataController(metadata)
	return metadata, err
}

func metadataController(meta *kmsg.MetadataResponse) (int32, error) {
	// In KRaft, Kafka advertises a broker that can forward admin requests.
	id := meta.ControllerID
	if id < 0 || !slices.ContainsFunc(meta.Brokers, func(broker kmsg.MetadataResponseBroker) bool { return broker.NodeID == id }) {
		return -1, fmt.Errorf("kafka metadata has no broker for controller ID %d", id)
	}
	return id, nil
}

func clusterBrokers(meta *kmsg.MetadataResponse) []Broker {
	brokers := make([]Broker, 0, len(meta.Brokers))
	for _, broker := range meta.Brokers {
		brokers = append(brokers, Broker{ID: broker.NodeID, Addr: net.JoinHostPort(broker.Host, strconv.Itoa(int(broker.Port)))})
	}
	return brokers
}

func (k *kafkaClient) requestContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), k.timeout)
}
