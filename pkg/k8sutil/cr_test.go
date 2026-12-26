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

package k8sutil

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	runtimeClient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
)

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

			got, err := RackAwarenessStateForPod(pod, cluster, nodes, logr.Discard())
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

	_, err := RackAwarenessStateForPod(pod, cr, forbiddenNodeReader{}, logr.Discard())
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
