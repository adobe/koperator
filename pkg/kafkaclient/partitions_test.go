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
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"
)

func TestPartitionHealthCountsLeaderlessPartitions(t *testing.T) {
	cluster := kfake.MustCluster(kfake.NumBrokers(1))
	t.Cleanup(cluster.Close)
	client := openTestClient(t, cluster)
	broker := testBrokerMetadata(t, cluster)
	cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
		if req.(*kmsg.MetadataRequest).Topics != nil {
			return nil, nil, false
		}
		cluster.KeepControl()
		resp := req.ResponseKind().(*kmsg.MetadataResponse)
		resp.Brokers = []kmsg.MetadataResponseBroker{broker}
		resp.Topics = []kmsg.MetadataResponseTopic{{
			Topic: kmsg.StringPtr("topic"),
			Partitions: []kmsg.MetadataResponseTopicPartition{
				{Partition: 0, Leader: 0, Replicas: []int32{0}},
				{Partition: 1, Leader: -1, Replicas: []int32{1}, OfflineReplicas: []int32{1}},
				{Partition: 2, Leader: -1, Replicas: []int32{1}, OfflineReplicas: []int32{1}},
			},
		}}
		return resp, nil, true
	})

	leaderless, brokers, err := client.PartitionHealth()
	require.NoError(t, err)
	require.Equal(t, 2, leaderless)
	require.Equal(t, []int32{0}, brokers)
}

func TestPartitionHealthDoesNotTrustAnEmptyBrokerList(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		emptyAnswers int32
		wantErr      bool
	}{
		"one broker lists no brokers":  {emptyAnswers: 1},
		"every broker lists no broker": {emptyAnswers: 100, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cluster, client := newReplicaCluster(t, kfake.SeedTopics(6, "topic"))
			var requests atomic.Int32
			cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
				cluster.KeepControl()
				if req.(*kmsg.MetadataRequest).Topics != nil || requests.Add(1) > tc.emptyAnswers {
					return nil, nil, false
				}
				return req.ResponseKind(), nil, true
			})
			leaderless, brokers, err := client.PartitionHealth()
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Zero(t, leaderless)
			require.Len(t, brokers, 3)
		})
	}
}
