// Copyright © 2020 Banzai Cloud
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//    http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resources

import (
	"bytes"

	"emperror.dev/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/json"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
)

const (
	// YAMLSeparator is a separator for multi-document YAML files.
	YAMLSeparator = "---"
)

type Objects []runtime.Object

type ObjectParser struct {
	scheme *runtime.Scheme
}

func NewObjectParser(scheme *runtime.Scheme) *ObjectParser {
	return &ObjectParser{
		scheme: scheme,
	}
}

func (p *ObjectParser) ParseYAMLToK8sObject(yaml []byte, yamlModifiers ...YAMLModifierFuncs) (runtime.Object, error) {
	for _, modifierFunc := range yamlModifiers {
		yaml = modifierFunc(yaml)
	}

	if p.scheme != nil {
		s := json.NewYAMLSerializer(json.DefaultMetaFactory, p.scheme, p.scheme)
		o, _, err := s.Decode(yaml, nil, nil)
		if err == nil {
			return o, nil
		}
	}

	r := bytes.NewReader(yaml)
	decoder := k8syaml.NewYAMLOrJSONDecoder(r, 1024)

	out := &unstructured.Unstructured{}
	err := decoder.Decode(out)
	if err != nil {
		return nil, errors.WrapIf(err, "error decoding object as unstructured")
	}
	return out, nil
}
