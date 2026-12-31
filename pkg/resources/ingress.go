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

package resources

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/pkg/util"
)

// ingressSearch names one search for unused objects: the one for one ingress of one KafkaCluster.
type ingressSearch struct {
	cluster types.UID
	ingress string
}

type ingressSearchDone struct {
	generation int64
	at         time.Time
}

// ingressSearches has the last successful search of each ingressSearch. It is empty after a restart of the operator.
var ingressSearches sync.Map

const ingressSearchInterval = 12 * time.Hour

// DeleteUnusedIngress deletes the objects with these labels and kinds that belong to one of the external listeners
// which do not use this ingress (envoy or contour). Objects with one of the listener labels in inUse stay.
//
// The lists go to the API server, so that the search sees the objects as they are now. To send fewer requests, it only
// runs after a change of the spec of the KafkaCluster, or if the last search is older than ingressSearchInterval. It does
// not schedule a reconcile for this.
func (r *Reconciler) DeleteUnusedIngress(log logr.Logger, ingress string, listeners, inUse []string, labels map[string]string, kinds ...schema.GroupVersionKind) error {
	if len(listeners) == 0 {
		return nil
	}
	search := ingressSearch{cluster: r.KafkaCluster.GetUID(), ingress: ingress}
	generation := r.KafkaCluster.GetGeneration()
	if last, found := ingressSearches.Load(search); found {
		if done := last.(ingressSearchDone); done.generation == generation && time.Since(done.at) < ingressSearchInterval {
			return nil
		}
	}
	ctx := context.Background()
	deleted := 0
	for _, kind := range kinds {
		var objects unstructured.UnstructuredList
		objects.SetGroupVersionKind(kind)
		err := r.List(ctx, &objects, client.InNamespace(r.KafkaCluster.GetNamespace()), client.MatchingLabels(labels))
		if meta.IsNoMatchError(err) {
			// Without the CRD, for example of Contour, there are no objects.
			continue
		}
		if err != nil {
			return errors.Wrapf(err, "error when getting list of %s ingress resources for deletion", ingress)
		}
		for i := range objects.Items {
			object := &objects.Items[i]
			label := object.GetLabels()[util.ExternalListenerLabelNameKey]
			listener := r.listenerOfIngress(label)
			if !slices.Contains(listeners, listener) || slices.Contains(inUse, label) ||
				util.ObjectManagedByClusterRegistry(object) || !object.GetDeletionTimestamp().IsZero() {
				continue
			}
			if err := r.Delete(ctx, object); client.IgnoreNotFound(err) != nil {
				return errors.Wrapf(err, "error when removing %s ingress resources", ingress)
			}
			log.V(1).Info(fmt.Sprintf("Deleted %s ingress '%s' resource '%s' for externalListener '%s'", ingress, kind.Kind, object.GetName(), listener))
			deleted++
		}
	}
	if deleted > 0 {
		log.Info(fmt.Sprintf("Removed '%d' resources for %s ingress", deleted, ingress))
	}
	ingressSearches.Store(search, ingressSearchDone{generation: generation, at: time.Now()})
	return nil
}

// listenerOfIngress returns the name of the external listener that an ingress object with this listener label belongs to.
// The label is the name of the listener, for Envoy also followed by "-" and the name of the ingress config. A listener
// can be named like the start of another one, so this is the longest name that fits. It can still be the wrong one: the
// config az1 of the listener ext has the same label as the listener ext-az1.
func (r *Reconciler) listenerOfIngress(label string) string {
	listener, longest := "", 0
	label = util.ConstructEListenerLabelName(util.IngressConfigGlobalName, label)
	for _, l := range r.KafkaCluster.Spec.ListenersConfig.ExternalListeners {
		name := util.ConstructEListenerLabelName(util.IngressConfigGlobalName, l.Name)
		if len(name) > longest && (label == name || strings.HasPrefix(label, name+"-")) {
			listener, longest = l.Name, len(name)
		}
	}
	return listener
}
