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
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	runtimeClient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
)

func Test_rackAwarenessLabelsToReadonlyConfig(t *testing.T) {
	type args struct {
		pod              *corev1.Pod
		cr               *v1beta1.KafkaCluster
		rackConfigValues []string
	}
	tests := []struct {
		name  string
		args  args
		want  v1beta1.RackAwarenessState
		want1 []v1beta1.Broker
	}{
		{
			name: "rack awareness state not set",
			args: args{
				pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							v1beta1.BrokerIdLabelKey: "0",
						},
					},
				},
				cr: &v1beta1.KafkaCluster{
					Spec: v1beta1.KafkaClusterSpec{
						Brokers: []v1beta1.Broker{
							{
								Id: 0,
							},
						},
					},
					Status: v1beta1.KafkaClusterStatus{},
				},
				rackConfigValues: []string{"us-east-2", "us-east-2a"},
			},
			want: "broker.rack=us-east-2,us-east-2a\n",
			want1: []v1beta1.Broker{
				{
					Id:             0,
					ReadOnlyConfig: "broker.rack=us-east-2,us-east-2a\n",
				},
			},
		},
		{
			name: "rack awareness state not set, broker.rack is set in broker read only config",
			args: args{
				pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							v1beta1.BrokerIdLabelKey: "0",
						},
					},
				},
				cr: &v1beta1.KafkaCluster{
					Spec: v1beta1.KafkaClusterSpec{
						Brokers: []v1beta1.Broker{
							{
								Id:             0,
								ReadOnlyConfig: "fake-readonly-config\n",
							},
						},
					},
					Status: v1beta1.KafkaClusterStatus{},
				},
				rackConfigValues: []string{"us-east-2", "us-east-2a"},
			},
			want: "broker.rack=us-east-2,us-east-2a\n",
			want1: []v1beta1.Broker{
				{
					Id:             0,
					ReadOnlyConfig: "fake-readonly-config\nbroker.rack=us-east-2,us-east-2a\n",
				},
			},
		},
		{
			name: "rack awareness state is set, broker radonly config not set",
			args: args{
				pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							v1beta1.BrokerIdLabelKey: "0",
						},
					},
				},
				cr: &v1beta1.KafkaCluster{
					Spec: v1beta1.KafkaClusterSpec{
						Brokers: []v1beta1.Broker{
							{
								Id: 0,
							},
						},
					},
					Status: v1beta1.KafkaClusterStatus{
						BrokersState: map[string]v1beta1.BrokerState{
							"0": {
								RackAwarenessState: "broker.rack=us-east-2,us-east-2a\n",
							},
						},
					},
				},
				rackConfigValues: []string{},
			},
			want: "broker.rack=us-east-2,us-east-2a\n",
			want1: []v1beta1.Broker{
				{
					Id:             0,
					ReadOnlyConfig: "broker.rack=us-east-2,us-east-2a\n",
				},
			},
		},
		{
			name: "rack awareness state is set, broker readonly config is set",
			args: args{
				pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							v1beta1.BrokerIdLabelKey: "0",
						},
					},
				},
				cr: &v1beta1.KafkaCluster{
					Spec: v1beta1.KafkaClusterSpec{
						Brokers: []v1beta1.Broker{
							{
								Id:             0,
								ReadOnlyConfig: "fake-readonly-config\nbroker.rack=us-east-2,us-east-2a\n",
							},
						},
					},
					Status: v1beta1.KafkaClusterStatus{
						BrokersState: map[string]v1beta1.BrokerState{
							"0": {
								RackAwarenessState: "broker.rack=us-east-2,us-east-2a\n",
							},
						},
					},
				},
				rackConfigValues: []string{},
			},
			want: "broker.rack=us-east-2,us-east-2a\n",
			want1: []v1beta1.Broker{
				{
					Id:             0,
					ReadOnlyConfig: "fake-readonly-config\nbroker.rack=us-east-2,us-east-2a\n",
				},
			},
		},
		{
			name: "rack awareness state is set, broker readonly config is set but broker.rack is missing",
			args: args{
				pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							v1beta1.BrokerIdLabelKey: "0",
						},
					},
				},
				cr: &v1beta1.KafkaCluster{
					Spec: v1beta1.KafkaClusterSpec{
						Brokers: []v1beta1.Broker{
							{
								Id:             0,
								ReadOnlyConfig: "fake-readonly-config\n",
							},
						},
					},
					Status: v1beta1.KafkaClusterStatus{
						BrokersState: map[string]v1beta1.BrokerState{
							"0": {
								RackAwarenessState: "broker.rack=us-east-2,us-east-2a\n",
							},
						},
					},
				},
				rackConfigValues: []string{},
			},
			want: "broker.rack=us-east-2,us-east-2a\n",
			want1: []v1beta1.Broker{
				{
					Id:             0,
					ReadOnlyConfig: "fake-readonly-config\nbroker.rack=us-east-2,us-east-2a\n",
				},
			},
		},
	}

	t.Parallel()

	for _, tt := range tests {
		tt := tt

		t.Run(tt.name, func(t *testing.T) {
			got, got1 := rackAwarenessLabelsToReadonlyConfig(tt.args.pod, tt.args.cr, tt.args.rackConfigValues)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("rackAwarenessLabelsToReadonlyConfig() got = %v, want %v", got, tt.want)
			}
			if !reflect.DeepEqual(got1, tt.want1) {
				t.Errorf("rackAwarenessLabelsToReadonlyConfig() got1 = %v, want %v", got1, tt.want1)
			}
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

// TestUpdateCrWithRackAwarenessConfigForbiddenIsTyped verifies that a forbidden Node read keeps its
// errorfactory.NodeAccessForbidden type through the StatusUpdateError wrap, so the controller can
// map it to a bounded requeue instead of the unbounded workqueue backoff.
func TestUpdateCrWithRackAwarenessConfigForbiddenIsTyped(t *testing.T) {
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

	_, err := UpdateCrWithRackAwarenessConfig(pod, cr, nil, forbiddenNodeReader{})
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
