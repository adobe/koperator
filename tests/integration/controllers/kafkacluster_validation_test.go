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

package tests

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

var _ = Describe("KafkaCluster schema validation", func() {
	It("rejects a cluster without brokers", func(ctx SpecContext) {
		cluster := createMinimalKafkaClusterCR("kafkacluster-no-brokers", "default")
		cluster.Spec.Brokers = []v1beta1.Broker{}

		err := k8sClient.Create(ctx, cluster, client.DryRunAll)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "unexpected result: %v", err)
		Expect(err).To(MatchError(ContainSubstring("spec.brokers")))
	})
})
