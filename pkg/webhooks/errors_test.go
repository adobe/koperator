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

package webhooks

import (
	"fmt"
	"testing"

	"emperror.dev/errors"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"

	banzaicloudv1alpha1 "github.com/banzaicloud/koperator/api/v1alpha1"
)

func TestIsAdmissionConnectionError(t *testing.T) {
	testCases := []struct {
		testName string
		err      error
		want     bool
	}{
		{
			testName: "correct error type and message",
			err:      apierrors.NewInternalError(errors.Wrap(errors.New("..."), cantConnectErrorMsg)),
			want:     true,
		},
		{
			testName: "incorrect both error type and message",
			err:      apierrors.NewServiceUnavailable("some other reason"),
			want:     false,
		},
		{
			testName: "incorrect error type with correct message component",
			err:      apierrors.NewBadRequest(cantConnectErrorMsg),
			want:     false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.testName, func(t *testing.T) {
			got := IsAdmissionCantConnect(tc.err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestIsInvalidReplicationFactor(t *testing.T) {
	kafkaTopic := banzaicloudv1alpha1.KafkaTopic{}
	var fieldErrs field.ErrorList
	logMsg := fmt.Sprintf("%s (available brokers: 2)", invalidReplicationFactorErrMsg)
	fieldErrs = append(fieldErrs, field.Invalid(field.NewPath("spec").Child("replicationFactor"), "4", logMsg))
	err := apierrors.NewInvalid(
		kafkaTopic.GetObjectKind().GroupVersionKind().GroupKind(),
		kafkaTopic.Name, fieldErrs)
	require.True(t, IsAdmissionInvalidReplicationFactor(err))

	err = apierrors.NewServiceUnavailable("some other reason")
	require.False(t, IsAdmissionInvalidReplicationFactor(err))

	err = apierrors.NewServiceUnavailable(invalidReplicationFactorErrMsg)
	require.False(t, IsAdmissionInvalidReplicationFactor(err))
}
