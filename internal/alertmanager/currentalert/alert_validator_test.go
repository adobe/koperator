// Copyright © 2020 Cisco Systems, Inc. and/or its affiliates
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

	emperror "emperror.dev/errors"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
)

func TestAlertValidators_ValidateAlert(t *testing.T) {
	t.Parallel()

	valid := addPvcValidator{Alert: &currentAlertStruct{
		Labels:      model.LabelSet{"persistentvolumeclaim": "test-pvc"},
		Annotations: model.LabelSet{"command": AddPvcCommand},
	}}
	t.Run("all valid", func(t *testing.T) {
		require.NoError(t, AlertValidators{valid}.ValidateAlert())
	})
	t.Run("collects all violations", func(t *testing.T) {
		validators := AlertValidators{
			addPvcValidator{Alert: &currentAlertStruct{
				Annotations: model.LabelSet{"command": AddPvcCommand},
			}},
			valid,
			upScaleValidator{Alert: &currentAlertStruct{
				Annotations: model.LabelSet{"command": UpScaleCommand},
			}},
		}
		err := validators.ValidateAlert()
		require.ErrorContains(t, err, "alert validation failed")
		require.Equal(t, []any{"violations", []string{
			"persistentvolumeclaim label doesn't exist",
			"kafka_cr label doesn't exist",
		}}, emperror.GetDetails(err))
	})
}
