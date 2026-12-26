// Copyright 2026 Adobe. All rights reserved.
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
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"
)

func newReplicaCluster(t *testing.T, opts ...kfake.Opt) (*kfake.Cluster, KafkaClient) {
	t.Helper()
	cluster := kfake.MustCluster(append([]kfake.Opt{kfake.NumBrokers(3)}, opts...)...)
	t.Cleanup(cluster.Close)
	return cluster, openTestClient(t, cluster)
}

func TestLiveBrokers(t *testing.T) {
	t.Parallel()

	t.Run("asks every broker without any topic", func(t *testing.T) {
		t.Parallel()
		cluster, client := newReplicaCluster(t, kfake.SeedTopics(6, "topic"))
		var requests atomic.Int32
		cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
			cluster.KeepControl()
			// A null list would ask for all topics.
			topics := req.(*kmsg.MetadataRequest).Topics
			assert.NotNil(t, topics)
			assert.Empty(t, topics)
			requests.Add(1)
			return nil, nil, false
		})
		live, err := client.LiveBrokers(t.Context())
		require.NoError(t, err)
		require.Equal(t, []int32{0, 1, 2}, live)
		require.EqualValues(t, 4, requests.Load())
	})

	t.Run("a cluster without topics lists its brokers", func(t *testing.T) {
		t.Parallel()
		_, client := newReplicaCluster(t)
		live, err := client.LiveBrokers(t.Context())
		require.NoError(t, err)
		require.Len(t, live, 3)
	})

	t.Run("a broker missing from the first answer is still asked", func(t *testing.T) {
		t.Parallel()
		cluster, client := newReplicaCluster(t)
		addrs := cluster.ListenAddrs()
		// Only the first answer is stale: it does not list the third broker.
		cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
			resp := req.ResponseKind().(*kmsg.MetadataResponse)
			for id, addr := range addrs[:2] {
				host, port, err := net.SplitHostPort(addr)
				assert.NoError(t, err)
				number, err := strconv.ParseInt(port, 10, 32)
				assert.NoError(t, err)
				resp.Brokers = append(resp.Brokers, kmsg.MetadataResponseBroker{NodeID: int32(id), Host: host, Port: int32(number)})
			}
			return resp, nil, true
		})
		live, err := client.LiveBrokers(t.Context())
		require.NoError(t, err)
		require.Equal(t, []int32{0, 1, 2}, live)
	})

	t.Run("one broker that does not answer makes the answer unusable", func(t *testing.T) {
		t.Parallel()
		cluster, client := newReplicaCluster(t)
		cluster.ControlKey(int16(kmsg.Metadata), func(kmsg.Request) (kmsg.Response, error, bool) {
			cluster.KeepControl()
			if cluster.CurrentNode() != 2 {
				return nil, nil, false
			}
			return nil, errors.New("closed"), true
		})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, err := client.LiveBrokers(ctx)
		require.Error(t, err)
	})

	t.Run("a slow broker runs into the deadline", func(t *testing.T) {
		t.Parallel()
		cluster, client := newReplicaCluster(t)
		cluster.ControlKey(int16(kmsg.Metadata), func(kmsg.Request) (kmsg.Response, error, bool) {
			cluster.KeepControl()
			if cluster.CurrentNode() == 2 {
				cluster.SleepControl(func() { time.Sleep(2 * time.Second) })
			}
			return nil, nil, false
		})
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		_, err := client.LiveBrokers(ctx)
		require.Error(t, err)
	})
}

func TestReplicaAssignments(t *testing.T) {
	t.Parallel()

	t.Run("lists the brokers and replica holders of one broker", func(t *testing.T) {
		t.Parallel()
		cluster, client := newReplicaCluster(t, kfake.SeedTopics(6, "topic"))
		var requests atomic.Int32
		cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
			cluster.KeepControl()
			if req.(*kmsg.MetadataRequest).Topics == nil {
				requests.Add(1)
				assert.EqualValues(t, 1, cluster.CurrentNode())
			}
			return nil, nil, false
		})
		got, err := client.ReplicaAssignments(t.Context(), 1)
		require.NoError(t, err)
		require.Len(t, got.Live, 3)
		require.NotEmpty(t, got.Assigned)
		require.EqualValues(t, 1, requests.Load())
	})

	t.Run("an empty topic list is not an answer", func(t *testing.T) {
		t.Parallel()
		_, client := newReplicaCluster(t)
		_, err := client.ReplicaAssignments(t.Context(), 0)
		require.Error(t, err)
	})

	t.Run("a topic with an error is not an answer", func(t *testing.T) {
		t.Parallel()
		cluster, client := newReplicaCluster(t, kfake.SeedTopics(6, "topic"))
		cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
			resp := req.ResponseKind().(*kmsg.MetadataResponse)
			topic := kmsg.NewMetadataResponseTopic()
			topic.Topic = kmsg.StringPtr("topic")
			topic.ErrorCode = kerr.UnknownServerError.Code
			resp.Brokers = []kmsg.MetadataResponseBroker{{NodeID: 0, Host: "127.0.0.1", Port: 1}}
			resp.Topics = []kmsg.MetadataResponseTopic{topic}
			return resp, nil, true
		})
		_, err := client.ReplicaAssignments(t.Context(), 0)
		require.Error(t, err)
	})
}

func TestLogDirs(t *testing.T) {
	t.Parallel()
	cluster := kfake.MustCluster(kfake.NumBrokers(1), kfake.SeedTopics(4, "topic"))
	t.Cleanup(cluster.Close)
	client := openTestClient(t, cluster)

	dirs, err := client.LogDirs(0)
	require.NoError(t, err)
	replicas := 0
	for _, dir := range dirs {
		require.NoError(t, dir.Err)
		replicas += dir.Replicas
	}
	require.Equal(t, 4, replicas)
}
