// Copyright © 2019 Cisco Systems, Inc. and/or its affiliates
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
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	runtimeClient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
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
	require.True(t, isRackRecorded(empty))
	cluster := rackCluster(true, "", "", empty)
	rack, found := getBrokerReadOnlyConfig(cluster.Spec.Brokers[0], cluster, logr.Discard()).Get("broker.rack")
	require.True(t, found)
	require.Empty(t, rack.Value())
}

// A broker config that does not parse: the broker config still gets the recorded rack, but the availability zone map
// gives the broker no rack, so that every broker counts as its own zone.
func TestRackOfUnparseableBrokerConfig(t *testing.T) {
	t.Parallel()
	cluster := rackCluster(true, "", "broker.rack;own", "broker.rack=zone-a\n")
	rack, found := getBrokerReadOnlyConfig(cluster.Spec.Brokers[0], cluster, logr.Discard()).Get("broker.rack")
	require.True(t, found)
	require.Equal(t, "zone-a", rack.Value())
	require.Equal(t, map[int32]string{0: "0"}, getBrokerAzMap(cluster))
}

// The recorded rack is kept, else the spec one is taken, else the node labels. The KafkaCluster is never changed.
func TestRackAwarenessStateForPod(t *testing.T) {
	t.Parallel()
	const (
		fromLabels = v1beta1.RackAwarenessState("broker.rack=us-east-2,us-east-2a\n")
		recorded   = v1beta1.RackAwarenessState("broker.rack=us-east-2,us-east-2b\n")
	)

	testCases := []struct {
		name          string
		recorded      v1beta1.RackAwarenessState
		clusterConfig string
		brokerConfig  string
		nodeLabels    map[string]string // nil: both labels
		want          v1beta1.RackAwarenessState
	}{
		{name: "nothing known: node labels", want: fromLabels},
		{name: "recorded rack is kept although the node differs", recorded: recorded, want: recorded},
		{name: "recorded rack is kept over the spec", recorded: recorded, brokerConfig: "broker.rack=own", want: recorded},
		{name: "rack of the spec is recorded", brokerConfig: "a=b\nbroker.rack=own", want: "broker.rack=own\n"},
		{name: "old value Configured with a rack in the spec", recorded: v1beta1.Configured, brokerConfig: "broker.rack=own", want: "broker.rack=own\n"},
		{name: "old value Configured", recorded: v1beta1.Configured, want: fromLabels},
		{name: "rack of the cluster config is not the broker's own", clusterConfig: "broker.rack=all", want: fromLabels},
		{name: "broker rack wins over cluster rack", clusterConfig: "broker.rack=all", brokerConfig: "broker.rack=own", want: "broker.rack=own\n"},
		{name: "a broker config that does not parse has no own rack", brokerConfig: "broker.rack;own", want: fromLabels},
		{name: "node without the labels: empty rack", nodeLabels: map[string]string{}, want: "broker.rack=\n"},
		{name: "node without the labels keeps the empty rack", nodeLabels: map[string]string{}, recorded: "broker.rack=\n", want: "broker.rack=\n"},
		{name: "labels that appear replace an empty rack", recorded: "broker.rack=\n", want: fromLabels},
		{name: "empty rack of the broker's own spec stays", recorded: "broker.rack=\n", brokerConfig: "broker.rack=", want: "broker.rack=\n"},
		{name: "node without the labels keeps the recorded rack", nodeLabels: map[string]string{}, recorded: recorded, want: recorded},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			nodeLabels := tc.nodeLabels
			if nodeLabels == nil {
				nodeLabels = map[string]string{"region": "us-east-2", "zone": "us-east-2a"}
			}
			nodes := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Labels: nodeLabels}}).Build()
			cluster := &v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					RackAwareness:  &v1beta1.RackAwareness{Labels: []string{"region", "zone"}},
					ReadOnlyConfig: tc.clusterConfig,
					Brokers:        []v1beta1.Broker{{Id: 0, ReadOnlyConfig: tc.brokerConfig}},
				},
				Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{"0": {RackAwarenessState: tc.recorded}}},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}},
				Spec:       corev1.PodSpec{NodeName: "node"},
			}
			spec := cluster.Spec.DeepCopy()

			got, err := rackAwarenessStateForPod(pod, cluster, nodes, logr.Discard())
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, *spec, cluster.Spec)
		})
	}
}

// forbiddenNodeReader simulates a ServiceAccount without the Node read permission.
type forbiddenNodeReader struct{}

func (forbiddenNodeReader) Get(_ context.Context, key runtimeClient.ObjectKey, obj runtimeClient.Object, _ ...runtimeClient.GetOption) error {
	if _, ok := obj.(*corev1.Node); ok {
		return apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, key.Name, errors.New("forbidden by test"))
	}
	return nil
}

func (forbiddenNodeReader) List(_ context.Context, _ runtimeClient.ObjectList, _ ...runtimeClient.ListOption) error {
	return nil
}

// TestRackAwarenessStateForPodForbiddenIsTyped verifies that a forbidden Node read keeps its
// errorfactory.NodeAccessForbidden type through the StatusUpdateError wrap, so the controller can
// map it to a bounded requeue instead of the unbounded workqueue backoff.
func TestRackAwarenessStateForPodForbiddenIsTyped(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}},
		Spec:       corev1.PodSpec{NodeName: "node-0"},
	}
	cr := &v1beta1.KafkaCluster{
		Spec: v1beta1.KafkaClusterSpec{
			RackAwareness: &v1beta1.RackAwareness{Labels: []string{"topology.kubernetes.io/zone"}},
			Brokers:       []v1beta1.Broker{{Id: 0}},
		},
	}

	_, err := rackAwarenessStateForPod(pod, cr, forbiddenNodeReader{}, logr.Discard())
	if err == nil {
		t.Fatal("expected an error from the forbidden Node read")
	}
	var nodeAccessForbidden errorfactory.NodeAccessForbidden
	if !errors.As(err, &nodeAccessForbidden) {
		t.Errorf("error %q is not typed as errorfactory.NodeAccessForbidden", err)
	}
	var statusUpdate errorfactory.StatusUpdateError
	if !errors.As(err, &statusUpdate) {
		t.Errorf("error %q is not typed as errorfactory.StatusUpdateError", err)
	}
	if !apierrors.IsForbidden(err) {
		t.Error("the original forbidden error must stay wrapped")
	}
}
