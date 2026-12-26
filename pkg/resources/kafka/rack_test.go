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

package kafka

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
)

func rackCluster(rackAwareness bool, clusterConfig string, brokerConfig string, state v1beta1.RackAwarenessState) *v1beta1.KafkaCluster {
	cluster := &v1beta1.KafkaCluster{
		Spec: v1beta1.KafkaClusterSpec{
			ReadOnlyConfig: clusterConfig,
			Brokers:        []v1beta1.Broker{{Id: 0, ReadOnlyConfig: brokerConfig}},
		},
		Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{"0": {RackAwarenessState: state}}},
	}
	if rackAwareness {
		cluster.Spec.RackAwareness = &v1beta1.RackAwareness{Labels: []string{"zone"}}
	}
	return cluster
}

// The rack recorded in the status is used when the spec has none, so that a manifest without it does not change the
// broker configuration.
func TestBrokerRackFromSpecThenStatus(t *testing.T) {
	t.Parallel()
	const recorded = v1beta1.RackAwarenessState("broker.rack=zone-a,rack-1\n")

	testCases := []struct {
		name    string
		cluster *v1beta1.KafkaCluster
		want    string // empty: no rack
	}{
		{name: "from status", cluster: rackCluster(true, "", "a=b", recorded), want: "zone-a,rack-1"},
		{name: "broker spec wins", cluster: rackCluster(true, "", "broker.rack=own", recorded), want: "own"},
		{name: "status wins over the cluster spec", cluster: rackCluster(true, "broker.rack=all", "", recorded), want: "zone-a,rack-1"},
		{name: "cluster spec without a recorded rack", cluster: rackCluster(true, "broker.rack=all", "", ""), want: "all"},
		{name: "no rack awareness", cluster: rackCluster(false, "", "", recorded)},
		{name: "old value Configured", cluster: rackCluster(true, "", "", v1beta1.Configured)},
		{name: "old value WaitingForRackAwareness", cluster: rackCluster(true, "", "", v1beta1.WaitingForRackAwareness)},
		{name: "nothing recorded", cluster: rackCluster(true, "", "", "")},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			config := getBrokerReadOnlyConfig(tc.cluster.Spec.Brokers[0], tc.cluster, logr.Discard())
			rack, found := config.Get("broker.rack")
			require.Equal(t, tc.want != "", found)
			if found {
				require.Equal(t, tc.want, rack.Value())
			}
			// The availability zone map falls back to one zone for each broker.
			wantZone := tc.want
			if wantZone == "" || tc.name == "cluster spec without a recorded rack" {
				wantZone = "0"
			}
			require.Equal(t, map[int32]string{0: wantZone}, getBrokerAzMap(tc.cluster))
		})
	}
}

// A rack in the spec, as the operator used to write it, and the same rack from the status render the same
// properties, so dropping the line from the manifest restarts nothing.
func TestRackFromStatusRendersLikeRackInSpec(t *testing.T) {
	t.Parallel()
	const recorded = v1beta1.RackAwarenessState("broker.rack=zone-a,rack-1\n")
	render := func(cluster *v1beta1.KafkaCluster) string {
		config := getBrokerReadOnlyConfig(cluster.Spec.Brokers[0], cluster, logr.Discard())
		config.Sort()
		return config.String()
	}
	inSpec := rackCluster(true, "x=y", "a=b\n"+string(recorded), recorded)
	stripped := rackCluster(true, "x=y", "a=b\n", recorded)
	require.Equal(t, render(inSpec), render(stripped))
}

// A broker on a node without the rack labels gets its ConfigMap, with an empty rack.
func TestEmptyRackIsARecordedRack(t *testing.T) {
	const empty = v1beta1.RackAwarenessState("broker.rack=\n")
	require.True(t, k8sutil.IsRackRecorded(empty))
	cluster := rackCluster(true, "", "", empty)
	rack, found := getBrokerReadOnlyConfig(cluster.Spec.Brokers[0], cluster, logr.Discard()).Get("broker.rack")
	require.True(t, found)
	require.Empty(t, rack.Value())
}
