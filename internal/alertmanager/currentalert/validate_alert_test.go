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

package currentalert

import (
	"testing"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestProcessAlertRejectsIncompleteAlerts shows that a wrong alert stops before the operator reads or changes a cluster.
func TestProcessAlertRejectsIncompleteAlerts(t *testing.T) {
	t.Parallel()
	pvc, cluster := model.LabelSet{"persistentvolumeclaim": "test-pvc"}, model.LabelSet{"kafka_cr": "test"}

	for name, tc := range map[string]struct {
		command       model.LabelValue
		incrementBy   model.LabelValue
		labels        model.LabelSet
		wantViolation string // empty: the alert is complete
	}{
		"addPvc":                        {command: AddPvcCommand, labels: pvc},
		"addPvc without PVC":            {command: AddPvcCommand, labels: cluster, wantViolation: "persistentvolumeclaim label doesn't exist"},
		"resizePvc":                     {command: ResizePvcCommand, incrementBy: "10Gi", labels: pvc},
		"resizePvc without PVC":         {command: ResizePvcCommand, incrementBy: "10Gi", labels: cluster, wantViolation: "persistentvolumeclaim label doesn't exist"},
		"resizePvc without size":        {command: ResizePvcCommand, labels: pvc, wantViolation: "incrementBy not valid quantity"},
		"resizePvc with a wrong size":   {command: ResizePvcCommand, incrementBy: "10Gb", labels: pvc, wantViolation: "incrementBy not valid quantity"},
		"upScale":                       {command: UpScaleCommand, labels: cluster},
		"upScale without the cluster":   {command: UpScaleCommand, labels: pvc, wantViolation: "kafka_cr label doesn't exist"},
		"downScale":                     {command: DownScaleCommand, labels: cluster},
		"downScale without the cluster": {command: DownScaleCommand, labels: pvc, wantViolation: "kafka_cr label doesn't exist"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := examiner{
				Alert:  &currentAlertStruct{Labels: tc.labels, Annotations: model.LabelSet{"command": tc.command, "incrementBy": tc.incrementBy}},
				Client: fake.NewClientBuilder().Build(),
				Log:    logr.Discard(),
			}
			processed, err := e.processAlert(t.Context(), disableScaling{})

			require.False(t, processed)
			require.Error(t, err)
			if tc.wantViolation == "" {
				require.NotContains(t, err.Error(), "alert validation failed")
				return
			}
			require.EqualError(t, err, "alert validation failed")
			require.Equal(t, []any{"violations", []string{tc.wantViolation}}, errors.GetDetails(err))
		})
	}

	t.Run("an unknown command is skipped", func(t *testing.T) {
		t.Parallel()
		e := examiner{Alert: &currentAlertStruct{Annotations: model.LabelSet{"command": "fake-command"}}}
		processed, err := e.processAlert(t.Context(), disableScaling{})
		require.NoError(t, err)
		require.False(t, processed)
	})
}
