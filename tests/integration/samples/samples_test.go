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

// Package samples checks the manifests in config/samples.
package samples

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

// The API server drops an unknown field, so a field at the wrong level of a sample has no effect and gives no error.
func TestSamplesMatchTheCRDs(t *testing.T) {
	config := filepath.Join("..", "..", "..", "config")
	env := &envtest.Environment{
		ErrorIfCRDPathMissing: true,
		CRDDirectoryPaths:     []string{filepath.Join(config, "base", "crds")},
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	c, err := client.New(cfg, client.Options{})
	require.NoError(t, err)

	checked := 0
	require.NoError(t, filepath.WalkDir(filepath.Join(config, "samples"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || filepath.Ext(path) != ".yaml" {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for docs := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(content), 4096); ; {
			obj := &unstructured.Unstructured{}
			if err := docs.Decode(&obj.Object); errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return err
			}
			if obj.GroupVersionKind().Group != v1beta1.GroupVersion.Group {
				continue
			}
			checked++
			obj.SetNamespace("default")
			if err := c.Create(context.Background(), obj, client.DryRunAll, client.FieldValidation("Strict")); err != nil {
				t.Errorf("%s: %v", path, err)
			}
		}
	}))
	require.NotZero(t, checked)
}
