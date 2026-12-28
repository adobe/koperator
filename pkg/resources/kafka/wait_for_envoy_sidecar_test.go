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

package kafka

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestWaitForEnvoySidecarExitCodes verifies that the wait-for-envoy-sidecar.sh script
// correctly translates exit code 143 (SIGTERM controlled shutdown) to 0, and propagates
// all other exit codes unchanged.
func TestWaitForEnvoySidecarExitCodes(t *testing.T) {
	tests := []struct {
		name         string
		kafkaExit    int
		expectedExit int
	}{
		{
			name:         "graceful shutdown (SIGTERM → exit 0)",
			kafkaExit:    143,
			expectedExit: 0,
		},
		{
			name:         "OOM kill (SIGKILL) propagated",
			kafkaExit:    137,
			expectedExit: 137,
		},
		{
			name:         "generic crash propagated",
			kafkaExit:    1,
			expectedExit: 1,
		},
		{
			name:         "normal exit propagated",
			kafkaExit:    0,
			expectedExit: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()

			// Create mock kafka-server-start.sh that exits with the desired code.
			binDir := filepath.Join(tmp, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatalf("create bin dir: %v", err)
			}
			stub := filepath.Join(binDir, "kafka-server-start.sh")
			stubContent := fmt.Sprintf("#!/bin/bash\nexit %d\n", tc.kafkaExit)
			if err := os.WriteFile(stub, []byte(stubContent), 0o755); err != nil {
				t.Fatalf("write stub: %v", err)
			}

			waitDir := filepath.Join(tmp, "wait")
			if err := os.MkdirAll(waitDir, 0o755); err != nil {
				t.Fatalf("create wait dir: %v", err)
			}

			cmd := exec.Command("bash", "-c", envoySidecarScript)
			cmd.Env = []string{
				"KAFKA_HOME=" + tmp,
				"WAIT_DIR=" + waitDir,
				// Leave ENVOY_SIDECAR_STATUS and CLUSTER_ID unset to skip those blocks.
			}

			err := cmd.Run()

			got := 0
			if err != nil {
				if exitErr, ok := err.(*exec.ExitError); ok {
					got = exitErr.ExitCode()
				} else {
					t.Fatalf("unexpected error running script: %v", err)
				}
			}

			if got != tc.expectedExit {
				t.Errorf("kafka exit %d: want script exit %d, got %d", tc.kafkaExit, tc.expectedExit, got)
			}
		})
	}
}

// Kafka does not start with two metrics exporters, so the script must add one only if the user has none.
func TestStartScriptAddsOneMetricsExporter(t *testing.T) {
	const agent = "/opt/jmx-exporter/jmx_prometheus.jar=9020:/etc/jmx-exporter/config.yaml"
	const exporter = "-javaagent:" + agent
	for name, test := range map[string]struct {
		env      string
		expected string
	}{
		"no options":                 {expected: exporter + " "},
		"switched off":               {env: "JMX_EXPORTER_AGENT="},
		"other options":              {env: "KAFKA_OPTS=-Da=b:9020:c", expected: exporter + " -Da=b:9020:c"},
		"other agent":                {env: "KAFKA_OPTS=-javaagent:/otel.jar", expected: exporter + " -javaagent:/otel.jar"},
		"other agent with arguments": {env: "KAFKA_OPTS=-javaagent:/jolokia.jar=port=8778,host=*", expected: exporter + " -javaagent:/jolokia.jar=port=8778,host=*"},
		"exporter only in the arguments": {
			env:      "KAFKA_OPTS=-javaagent:/jmxtrans.jar=/etc/jmx-exporter/a.xml -javaagent:/jolokia.jar=port=8778,id=k:9092:1",
			expected: exporter + " -javaagent:/jmxtrans.jar=/etc/jmx-exporter/a.xml -javaagent:/jolokia.jar=port=8778,id=k:9092:1",
		},
		"copy of the operator's":    {env: "KAFKA_OPTS=" + exporter + " -Da=b", expected: exporter + " -Da=b"},
		"copy after another option": {env: "KAFKA_OPTS=-Da=b " + exporter, expected: "-Da=b " + exporter},
		"other port": {
			env:      "KAFKA_OPTS=-javaagent:/libs/jmx_prometheus_javaagent-1.0.1.jar=0.0.0.0:9404:/c.yaml",
			expected: "-javaagent:/libs/jmx_prometheus_javaagent-1.0.1.jar=0.0.0.0:9404:/c.yaml",
		},
		"other jar name":      {env: "KAFKA_OPTS=-javaagent:/metrics.jar=9404:/c.yaml", expected: "-javaagent:/metrics.jar=9404:/c.yaml"},
		"without a port":      {env: "KAFKA_OPTS=-javaagent:/jmx-exporter.jar=/c.yaml", expected: "-javaagent:/jmx-exporter.jar=/c.yaml"},
		"in the JVM options":  {env: "KAFKA_JVM_PERFORMANCE_OPTS=-server " + exporter},
		"in the Java options": {env: "JAVA_TOOL_OPTIONS=" + exporter},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			if err := os.MkdirAll(filepath.Join(home, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			for _, tool := range []string{"kafka-storage", "kafka-server-start"} {
				stub := fmt.Sprintf("#!/bin/bash\necho \"%s=${KAFKA_OPTS}.\"\n", tool)
				if err := os.WriteFile(filepath.Join(home, "bin", tool+".sh"), []byte(stub), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "-c", envoySidecarScript)
			cmd.Env = []string{"KAFKA_HOME=" + home, "WAIT_DIR=" + home, "CLUSTER_ID=id", "JMX_EXPORTER_AGENT=" + agent, test.env}
			output, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			if expected := "\nkafka-server-start=" + test.expected + ".\n"; !strings.Contains(string(output), expected) {
				t.Errorf("want %q in %q", expected, output)
			}
			// The storage tool runs before the server and gets the options of the user unchanged.
			kafkaOpts := strings.TrimPrefix(test.env, "KAFKA_OPTS=")
			if kafkaOpts == test.env {
				kafkaOpts = ""
			}
			if expected := "\nkafka-storage=" + kafkaOpts + ".\n"; !strings.Contains(string(output), expected) {
				t.Errorf("want %q in %q", expected, output)
			}
		})
	}
}
