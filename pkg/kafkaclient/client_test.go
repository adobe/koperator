// Copyright © 2019 Cisco Systems, Inc. and/or its affiliates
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
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/banzaicloud/koperator/pkg/errorfactory"
)

func TestOpen(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(1))
	t.Cleanup(cluster.Close)
	client := openTestClient(t, cluster)
	require.Equal(t, 1, client.NumBrokers())
	require.Equal(t, map[int32]string{0: cluster.ListenAddrs()[0]}, client.Brokers())
}

func TestOpenUnreachable(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())

	client := New(&KafkaConfig{BrokerURI: addr, OperationTimeout: 1})
	var unreachable errorfactory.BrokersUnreachable
	require.ErrorAs(t, client.Open(t.Context()), &unreachable)
	require.NoError(t, client.Close())
}

func TestOpenBoundsProtocolNegotiation(t *testing.T) {
	t.Parallel()
	// Accept connections in the kernel without replying to any Kafka requests.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	client := New(&KafkaConfig{BrokerURI: listener.Addr().String()})
	start := time.Now()
	var unreachable errorfactory.BrokersUnreachable
	require.ErrorAs(t, client.Open(t.Context()), &unreachable)
	require.Less(t, time.Since(start), 8*time.Second)
}

// Each case gives the time that the first and the second connection need to answer.
func TestOpenStartsASecondConnection(t *testing.T) {
	t.Parallel()
	const frozen = time.Hour
	for name, tc := range map[string]struct {
		answersAfter [2]time.Duration
		want         time.Duration
		fails        bool
	}{
		"first answers in time":  {answersAfter: [2]time.Duration{time.Second, frozen}, want: time.Second},
		"first is frozen":        {answersAfter: [2]time.Duration{frozen, 0}, want: kafkaSecondTryDelay},
		"both are slow":          {answersAfter: [2]time.Duration{4 * time.Second, 4 * time.Second}, want: 4 * time.Second},
		"both are frozen":        {answersAfter: [2]time.Duration{frozen, frozen}, want: kafkaStartupTimeout, fails: true},
		"second is slow as well": {answersAfter: [2]time.Duration{frozen, 2 * time.Second}, want: 4 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, client, dial := newTimedKafka(t, 0, kfake.NumBrokers(1))
				started := time.Now()
				slowDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
					var wait time.Duration
					if now := time.Since(started); now == 0 {
						wait = tc.answersAfter[0]
					} else if now == kafkaSecondTryDelay {
						wait = tc.answersAfter[1]
					}
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(wait):
						return dial(ctx, network, addr)
					}
				}
				err := client.open(t.Context(), kgo.Dialer(slowDial))
				require.Equal(t, tc.want, time.Since(started))
				if tc.fails {
					var unreachable errorfactory.BrokersUnreachable
					require.ErrorAs(t, err, &unreachable)
					return
				}
				require.NoError(t, err)
			})
		})
	}
}

func TestOpenContextCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cluster, client, dial := newTimedKafka(t, 0, kfake.NumBrokers(1))
		ctx, cancel := context.WithCancel(t.Context())
		release := make(chan struct{})
		defer close(release)
		cluster.ControlKey(int16(kmsg.ApiVersions), func(kmsg.Request) (kmsg.Response, error, bool) {
			cancel()
			<-release
			return nil, nil, false
		})
		started := time.Now()
		require.ErrorIs(t, client.open(ctx, kgo.Dialer(dial)), context.Canceled)
		require.Zero(t, time.Since(started))
	})
}

func TestAdmissionDeadlineAcrossKafkaStages(t *testing.T) {
	t.Parallel()
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cluster, client, dial := newTimedKafka(t, 0, kfake.NumBrokers(1), kfake.SeedTopics(1, "visible"))
				ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
				defer cancel()
				var metadataReads atomic.Int32
				cluster.ControlKey(int16(kmsg.Metadata), func(kmsg.Request) (kmsg.Response, error, bool) {
					cluster.KeepControl()
					switch metadataReads.Add(1) {
					case 1, 2:
						time.Sleep(500 * time.Millisecond)
					case 3:
						time.Sleep(3 * time.Second)
					default:
						time.Sleep(time.Second)
					}
					return nil, nil, false
				})
				var configReads atomic.Int32
				release := make(chan struct{})
				defer close(release)
				cluster.ControlKey(int16(kmsg.DescribeConfigs), func(kmsg.Request) (kmsg.Response, error, bool) {
					cluster.KeepControl()
					if configReads.Add(1) == 1 && retry {
						time.Sleep(time.Second)
						return nil, io.EOF, true
					}
					<-release
					return nil, nil, false
				})
				started := time.Now()
				require.NoError(t, client.open(ctx, kgo.Dialer(dial)))
				_, err := client.GetTopic(ctx, "visible")
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, 9*time.Second, time.Since(started))
				if retry {
					require.Equal(t, int32(4), metadataReads.Load())
					require.Equal(t, int32(2), configReads.Load())
				}
			})
		})
	}
}

func TestGetTopicCancellation(t *testing.T) {
	t.Parallel()
	for _, stage := range []int16{int16(kmsg.Metadata), int16(kmsg.DescribeConfigs)} {
		t.Run(fmt.Sprintf("key=%d", stage), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cluster, client, dial := newTimedKafka(t, 0, kfake.NumBrokers(1), kfake.SeedTopics(1, "visible"))
				require.NoError(t, client.open(t.Context(), kgo.Dialer(dial)))
				ctx, cancel := context.WithCancel(t.Context())
				release := make(chan struct{})
				defer close(release)
				cluster.ControlKey(stage, func(kmsg.Request) (kmsg.Response, error, bool) {
					cancel()
					<-release
					return nil, nil, false
				})
				started := time.Now()
				_, err := client.GetTopic(ctx, "visible")
				require.ErrorIs(t, err, context.Canceled)
				require.Zero(t, time.Since(started))
			})
		})
	}
}

func TestOpenRequiresReachableAdvertisedController(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(1))
	t.Cleanup(cluster.Close)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := int32(listener.Addr().(*net.TCPAddr).Port)
	require.NoError(t, listener.Close())
	cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		resp := req.ResponseKind().(*kmsg.MetadataResponse)
		resp.ControllerID = 1
		resp.Brokers = []kmsg.MetadataResponseBroker{{NodeID: 1, Host: "127.0.0.1", Port: port}}
		return resp, nil, true
	})
	client := New(&KafkaConfig{BrokerURI: cluster.ListenAddrs()[0], OperationTimeout: 1})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	var notReady errorfactory.BrokersNotReady
	require.ErrorAs(t, client.Open(t.Context()), &notReady)
}

func TestOpenRetriesControllerMetadataRead(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(2))
	t.Cleanup(cluster.Close)
	var metadataReads, controllerReads atomic.Int32
	cluster.ControlKey(int16(kmsg.Metadata), func(kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		metadataReads.Add(1)
		if cluster.CurrentNode() == 1 && controllerReads.Add(1) == 1 {
			return nil, io.EOF, true
		}
		return nil, nil, false
	})
	client := openTestClient(t, cluster)
	require.Equal(t, 2, client.NumBrokers())
	require.Equal(t, int32(4), metadataReads.Load()) // Discovery and controller check, then both again after the EOF.
	require.GreaterOrEqual(t, controllerReads.Load(), int32(2))
}

func TestOpenRediscoversAnUnreachableController(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(1))
	t.Cleanup(cluster.Close)
	broker := testBrokerMetadata(t, cluster)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	unreachable := kmsg.MetadataResponseBroker{NodeID: 1, Host: "127.0.0.1", Port: int32(listener.Addr().(*net.TCPAddr).Port)}
	require.NoError(t, listener.Close())
	var firstMetadata sync.Once
	cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		resp := req.ResponseKind().(*kmsg.MetadataResponse)
		resp.Brokers, resp.ControllerID = []kmsg.MetadataResponseBroker{broker}, broker.NodeID
		firstMetadata.Do(func() {
			resp.Brokers = append(resp.Brokers, unreachable)
			resp.ControllerID = unreachable.NodeID
		})
		return resp, nil, true
	})
	client := New(&KafkaConfig{BrokerURI: cluster.ListenAddrs()[0], OperationTimeout: 2})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	require.NoError(t, client.Open(t.Context()))
	require.Equal(t, map[int32]string{0: cluster.ListenAddrs()[0]}, client.Brokers())
}

func TestOpenRejectsIncompleteControllerReply(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(1))
	t.Cleanup(cluster.Close)
	var requests atomic.Int32
	cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		if requests.Add(1) == 1 {
			return nil, nil, false
		}
		return req.ResponseKind(), nil, true
	})
	client := New(&KafkaConfig{BrokerURI: cluster.ListenAddrs()[0]})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	var notReady errorfactory.BrokersNotReady
	require.ErrorAs(t, client.Open(t.Context()), &notReady)
}

func TestOpenTLSDoesNotFallBackToPlaintext(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(1))
	t.Cleanup(cluster.Close)
	client := New(&KafkaConfig{BrokerURI: cluster.ListenAddrs()[0], UseSSL: true, OperationTimeout: 1})
	var unreachable errorfactory.BrokersUnreachable
	require.ErrorAs(t, client.Open(t.Context()), &unreachable)
	require.NoError(t, client.Close())
}

func TestOpenWithoutBrokerMetadata(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(1))
	t.Cleanup(cluster.Close)
	cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		return req.ResponseKind(), nil, true
	})
	client := New(&KafkaConfig{BrokerURI: cluster.ListenAddrs()[0], OperationTimeout: 1})
	var notReady errorfactory.BrokersNotReady
	require.ErrorAs(t, client.Open(t.Context()), &notReady)
	require.Zero(t, client.NumBrokers())
	require.NoError(t, client.Close())
}

func TestOpenWithoutControllerMetadata(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(1))
	t.Cleanup(cluster.Close)
	broker := testBrokerMetadata(t, cluster)
	cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		resp := req.ResponseKind().(*kmsg.MetadataResponse)
		resp.ControllerID = -1
		resp.Brokers = []kmsg.MetadataResponseBroker{broker}
		return resp, nil, true
	})

	client := New(&KafkaConfig{BrokerURI: cluster.ListenAddrs()[0], OperationTimeout: 1})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	var notReady errorfactory.BrokersNotReady
	require.ErrorAs(t, client.Open(t.Context()), &notReady)
}

func TestCloseAndReopen(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(1))
	t.Cleanup(cluster.Close)
	client := openTestClient(t, cluster)
	require.NoError(t, client.Close())
	_, err := client.ListTopics()
	require.Error(t, err)
	require.NoError(t, client.Open(t.Context()))
	_, err = client.ListTopics()
	require.NoError(t, err)
}

// One client is used for a whole reconcile, which can restart any of the brokers.
func TestClientSurvivesTheRestartOfEachBroker(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(3), kfake.SeedTopics(3, "topic"))
	t.Cleanup(cluster.Close)
	client := openTestClient(t, cluster)
	started := time.Now()
	for id := range int32(3) {
		require.NoError(t, cluster.RemoveNode(id))
		for range 5 {
			_, listed, err := client.PartitionHealth()
			require.NoError(t, err)
			require.Len(t, listed, 2)
		}
		_, _, err := cluster.AddNode(id, 0) // on another port, like a new pod with a new address
		require.NoError(t, err)
		_, err = client.DescribePerBrokerConfig(id, nil)
		require.NoError(t, err)
	}
	require.Less(t, time.Since(started), 10*time.Second)
}

// supportKRaftRequests makes the fake cluster, which does not know these requests, list them as supported.
func supportKRaftRequests(cluster *kfake.Cluster) {
	cluster.ControlKey(int16(kmsg.ApiVersions), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		response := req.ResponseKind().(*kmsg.ApiVersionsResponse)
		for _, key := range []kmsg.Key{kmsg.ApiVersions, kmsg.Metadata, kmsg.DescribeQuorum, kmsg.UnregisterBroker} {
			response.ApiKeys = append(response.ApiKeys, kmsg.ApiVersionsResponseApiKey{ApiKey: int16(key), MaxVersion: 1})
		}
		return response, nil, true
	})
}

func TestClientDoesNotWaitForeverForAFrozenBroker(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cluster, client, dial := newTimedKafka(t, 0, kfake.NumBrokers(1))
		supportKRaftRequests(cluster)
		require.NoError(t, client.open(t.Context(), kgo.Dialer(dial)))
		release := make(chan struct{})
		defer close(release)
		cluster.Control(func(kmsg.Request) (kmsg.Response, error, bool) {
			<-release
			return nil, nil, false
		})
		started := time.Now()
		_, err := client.ActiveController(true)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, kafkaStartupTimeout, time.Since(started))
		started = time.Now()
		_, _, err = client.ReplicaHealth()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, time.Duration(kafkaDefaultTimeout)*time.Second, time.Since(started))
	})
}

func TestActiveController(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(1))
	t.Cleanup(cluster.Close)
	supportKRaftRequests(cluster)
	client := openTestClient(t, cluster)
	id, err := client.ActiveController(false)
	require.NoError(t, err)
	require.Equal(t, int32(0), id)

	var errorCode int16
	cluster.ControlKey(int16(kmsg.DescribeQuorum), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		request := req.(*kmsg.DescribeQuorumRequest)
		require.Equal(t, "__cluster_metadata", request.Topics[0].Topic)
		response := req.ResponseKind().(*kmsg.DescribeQuorumResponse)
		response.Topics = []kmsg.DescribeQuorumResponseTopic{{Topic: request.Topics[0].Topic,
			Partitions: []kmsg.DescribeQuorumResponseTopicPartition{{LeaderID: 7, ErrorCode: errorCode}}}}
		return response, nil, true
	})
	id, err = client.ActiveController(true)
	require.NoError(t, err)
	require.Equal(t, int32(7), id)
	errorCode = kerr.NotLeaderForPartition.Code
	_, err = client.ActiveController(true)
	require.ErrorIs(t, err, kerr.NotLeaderForPartition)
}

func TestUnregisterBroker(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(1))
	t.Cleanup(cluster.Close)
	supportKRaftRequests(cluster)
	client := openTestClient(t, cluster)
	for _, tc := range []struct{ answer, want error }{
		{nil, nil}, {kerr.BrokerIDNotRegistered, nil}, {kerr.ClusterAuthorizationFailed, kerr.ClusterAuthorizationFailed},
	} {
		cluster.ControlKey(int16(kmsg.UnregisterBroker), func(req kmsg.Request) (kmsg.Response, error, bool) {
			require.Equal(t, int32(4), req.(*kmsg.UnregisterBrokerRequest).BrokerID)
			response := req.ResponseKind().(*kmsg.UnregisterBrokerResponse)
			if tc.answer != nil {
				response.ErrorCode = tc.answer.(*kerr.Error).Code
			}
			return response, nil, true
		})
		require.ErrorIs(t, client.UnregisterBroker(4), tc.want)
	}
}
