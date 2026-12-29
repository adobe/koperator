// Copyright © 2023 Cisco Systems, Inc. and/or its affiliates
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

package scale

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/banzaicloud/go-cruise-control/pkg/client"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

func TestParseBrokerIDsAndLogDirToMap(t *testing.T) {
	testCases := []struct {
		testName            string
		brokerIDsAndLogDirs string
		want                map[int32][]string
		wantErr             bool
	}{
		{
			testName:            "valid input",
			brokerIDsAndLogDirs: "102-/kafka-logs3/kafka,101-/kafka-logs3/kafka,101-/kafka-logs2/kafka",
			want: map[int32][]string{
				101: {"/kafka-logs3/kafka", "/kafka-logs2/kafka"},
				102: {"/kafka-logs3/kafka"},
			},
			wantErr: false,
		},
		{
			testName:            "a log dir that contains a dash",
			brokerIDsAndLogDirs: "1-/kafka-logs-2/kafka",
			want:                map[int32][]string{1: {"/kafka-logs-2/kafka"}},
		},
		{
			testName:            "empty input",
			brokerIDsAndLogDirs: "",
			want:                map[int32][]string{},
			wantErr:             false,
		},
		{
			testName:            "invalid format",
			brokerIDsAndLogDirs: "1-dirA,2-dirB,1",
			want:                nil,
			wantErr:             true,
		},
		{
			testName:            "invalid broker ID",
			brokerIDsAndLogDirs: "1-dirA,abc-dirB,1-dirC",
			want:                nil,
			wantErr:             true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.testName, func(t *testing.T) {
			got, err := parseBrokerIDsAndLogDirsToMap(tc.brokerIDsAndLogDirs)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}
}

// Only the list is sent: the request defaults of the client would also change the concurrency limits.
func TestDropRecentlyRemovedBrokers(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		var method, path string
		var query url.Values
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method, path, query = r.Method, r.URL.Path, r.URL.Query()
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"errorMessage": "failed", "version": 1}`))
		}))
		scaler, err := NewCruiseControlScaler(context.Background(), server.URL+"/kafkacruisecontrol")
		require.NoError(t, err)

		err = scaler.DropRecentlyRemovedBrokers(context.Background(), "1", "102")
		require.Equal(t, status != http.StatusOK, err != nil, "status %d: %v", status, err)
		require.Equal(t, http.MethodPost, method)
		require.Equal(t, "/kafkacruisecontrol/admin", path)
		require.Equal(t, "1,102", query.Get("drop_recently_removed_brokers"))
		query.Del("drop_recently_removed_brokers")
		query.Del("json")
		require.Empty(t, query)
		server.Close()
	}
}

// The requests that move data send exactly these parameters.
func TestTaskRequests(t *testing.T) {
	defaults := "allow_capacity_estimation=true&data_from=VALID_WINDOWS&dryrun=false&json=true&use_ready_default_goals=true"
	exclude := map[string]string{ParamExcludeDemoted: "true", ParamExcludeRemoved: "true"}
	with := func(key, value string) map[string]string {
		params := maps.Clone(exclude)
		params[key] = value
		params["unknown"] = "ignored"
		return params
	}
	type call func(CruiseControlScaler, context.Context, map[string]string) (*Result, error)
	for name, tc := range map[string]struct {
		call   call
		params map[string]string
		bad    map[string]string
		path   string
		query  string
	}{
		"add brokers": {CruiseControlScaler.AddBrokersWithParams, with(ParamBrokerID, "1,102"), with(ParamBrokerID, "x"), "add_broker",
			defaults + "&brokerid=1,102&exclude_recently_demoted_brokers=true&exclude_recently_removed_brokers=true"},
		"remove brokers": {CruiseControlScaler.RemoveBrokersWithParams, with(ParamBrokerID, "1,102"), with(ParamExcludeRemoved, "x"), "remove_broker",
			defaults + "&brokerid=1,102&exclude_recently_demoted_brokers=true&exclude_recently_removed_brokers=true"},
		"rebalance": {CruiseControlScaler.RebalanceWithParams, with(ParamDestbrokerIDs, "1,102"), with(ParamRebalanceDisk, "x"), "rebalance",
			defaults + "&destination_broker_ids=1,102&exclude_recently_demoted_brokers=true&exclude_recently_removed_brokers=true"},
		"rebalance disks": {CruiseControlScaler.RebalanceWithParams, map[string]string{ParamDestbrokerIDs: "1", ParamRebalanceDisk: "true"},
			with(ParamDestbrokerIDs, "1,"), "rebalance", defaults + "&destination_broker_ids=1&rebalance_disk=true"},
		"remove disks": {CruiseControlScaler.RemoveDisksWithParams, with(ParamBrokerIDAndLogDirs, "1-/logs/kafka"),
			with(ParamBrokerIDAndLogDirs, "1"), "remove_disks", "brokerid_and_logdirs=1-/logs/kafka&dryrun=false&json=true"},
	} {
		t.Run(name, func(t *testing.T) {
			var requests []*url.URL
			status := http.StatusOK
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.URL)
				w.Header().Set("User-Task-ID", "task")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"summary": {"numReplicaMovements": 7}, "version": 1}`))
			}))
			defer server.Close()
			scaler, err := NewCruiseControlScaler(t.Context(), server.URL+"/kafkacruisecontrol")
			require.NoError(t, err)

			result, err := tc.call(scaler, t.Context(), tc.bad)
			require.Error(t, err)
			require.Nil(t, result)
			require.Empty(t, requests, "wrong parameters must not reach Cruise Control")

			result, err = tc.call(scaler, t.Context(), tc.params)
			require.NoError(t, err)
			require.Len(t, requests, 1)
			require.Equal(t, "/kafkacruisecontrol/"+tc.path, requests[0].Path)
			want, err := url.ParseQuery(tc.query)
			require.NoError(t, err)
			require.Equal(t, want, requests[0].Query())
			require.Equal(t, "task", result.TaskID)
			require.Equal(t, http.StatusOK, result.ResponseStatusCode)
			require.Contains(t, result.RequestURL, tc.path)
			require.NotEmpty(t, result.StartedAt)
			require.Equal(t, v1beta1.CruiseControlTaskActive, result.State)
			require.EqualValues(t, 7, result.Result.Summary.NumReplicaMovements)

			status = http.StatusInternalServerError
			result, err = tc.call(scaler, t.Context(), tc.params)
			require.Error(t, err)
			require.Equal(t, err, result.Err)
			require.Equal(t, v1beta1.CruiseControlTaskCompletedWithError, result.State)
			require.Equal(t, http.StatusInternalServerError, result.ResponseStatusCode)
			require.Equal(t, "task", result.TaskID)
			require.Nil(t, result.Result)
		})
	}
}

// answerWith returns a scaler for a Cruise Control that always gives this answer.
func answerWith(t *testing.T, status int, body string) CruiseControlScaler {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("User-Task-ID", "task")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	scaler, err := NewCruiseControlScaler(t.Context(), server.URL+"/kafkacruisecontrol")
	require.NoError(t, err)
	return scaler
}

func TestStatus(t *testing.T) {
	state := func(monitor, executor, proposalReady, goal string) string {
		return `{"MonitorState": {"state": "` + monitor + `"}, "ExecutorState": {"state": "` + executor + `"},
			"AnalyzerState": {"isProposalReady": ` + proposalReady + `, "goalReadiness": [{"name": "RackAwareGoal", "status": "ready"},
			{"name": "DiskCapacityGoal", "status": "` + goal + `"}]}, "version": 1}`
	}
	for _, tc := range []struct {
		name        string
		body        string
		ready       bool
		inExecution bool
	}{
		{name: "ready", body: state("RUNNING", "NO_TASK_IN_PROGRESS", "true", "ready"), ready: true},
		{name: "moves replicas", body: state("RUNNING", "INTER_BROKER_REPLICA_MOVEMENT_TASK_IN_PROGRESS", "true", "ready"), ready: true, inExecution: true},
		{name: "loads samples", body: state("LOADING", "NO_TASK_IN_PROGRESS", "true", "ready")},
		{name: "no proposal", body: state("RUNNING", "NO_TASK_IN_PROGRESS", "false", "ready")},
		{name: "a goal is not ready", body: state("RUNNING", "NO_TASK_IN_PROGRESS", "true", "notReady")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scaler := answerWith(t, http.StatusOK, tc.body)
			require.Equal(t, tc.ready, scaler.IsReady(t.Context()))
			status, err := scaler.Status(t.Context())
			require.NoError(t, err)
			require.NotNil(t, status.State)
			require.Equal(t, tc.ready, status.Status.IsReady())
			require.Equal(t, tc.inExecution, status.Status.InExecution())

			// The same answer, for a request that took too long and became a task.
			quoted, err := json.Marshal(tc.body)
			require.NoError(t, err)
			status, err = answerWith(t, http.StatusOK, `{"userTasks": [{"UserTaskId": "task", "Status": "Completed", "originalResponse": `+
				string(quoted)+`}], "version": 1}`).StatusTask(t.Context(), "task")
			require.NoError(t, err)
			require.Equal(t, v1beta1.CruiseControlTaskCompleted, status.TaskResult.State)
			require.Equal(t, tc.ready, status.Status.IsReady())
			require.Equal(t, tc.inExecution, status.Status.InExecution())
		})
	}
	t.Run("Cruise Control fails", func(t *testing.T) {
		require.False(t, answerWith(t, http.StatusInternalServerError, `{"errorMessage": "failed", "version": 1}`).IsReady(t.Context()))
	})
}

func TestStatusTaskWithoutResult(t *testing.T) {
	const running = `{"UserTaskId": "task", "Status": "InExecution"}`
	for name, tc := range map[string]struct {
		tasks string
		want  v1beta1.CruiseControlUserTaskState
	}{
		"still runs":          {running, v1beta1.CruiseControlTaskInExecution},
		"forgotten":           {"", v1beta1.CruiseControlTaskCompletedWithError},
		"more tasks than one": {running + "," + running, ""},
	} {
		t.Run(name, func(t *testing.T) {
			status, err := answerWith(t, http.StatusOK, `{"userTasks": [`+tc.tasks+`], "version": 1}`).StatusTask(t.Context(), "task")
			require.Nil(t, status.Status)
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "task", status.TaskResult.TaskID)
			require.Equal(t, tc.want, status.TaskResult.State)
		})
	}
}

// Whether a removed broker still has to be drained depends on this list.
func TestBrokersWithState(t *testing.T) {
	scaler := answerWith(t, http.StatusOK, `{"brokers": [{"Broker": 0, "BrokerState": "ALIVE"}, {"Broker": 1, "BrokerState": "DEAD"},
		{"Broker": 2, "BrokerState": "NEW"}, {"Broker": 3, "BrokerState": "ALIVE"}], "version": 1}`)
	brokers, err := scaler.BrokersWithState(t.Context(), KafkaBrokerAlive, KafkaBrokerNew)
	require.NoError(t, err)
	require.Equal(t, []string{"0", "2", "3"}, brokers)

	_, err = answerWith(t, http.StatusInternalServerError, `{"errorMessage": "failed", "version": 1}`).BrokersWithState(t.Context(), KafkaBrokerAlive)
	require.Error(t, err)
}

func TestLogDirsByBroker(t *testing.T) {
	logDirs, err := answerWith(t, http.StatusOK, `{"KafkaBrokerState": {
		"OnlineLogDirsByBrokerId": {"0": ["/a", "/b"], "1": ["/a"]},
		"OfflineLogDirsByBrokerId": {"1": ["/b"], "2": ["/a"]}}, "version": 1}`).LogDirsByBroker(t.Context())
	require.NoError(t, err)
	require.Equal(t, map[string]map[LogDirState][]string{
		"0": {LogDirStateOnline: {"/a", "/b"}, LogDirStateOffline: {}},
		"1": {LogDirStateOnline: {"/a"}, LogDirStateOffline: {"/b"}},
		"2": {LogDirStateOnline: {}, LogDirStateOffline: {"/a"}},
	}, logDirs)
}

func TestCruiseControlURLFromKafkaCluster(t *testing.T) {
	cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "ns"}}
	require.Equal(t, "http://kafka-cruisecontrol-svc.ns.svc.cluster.local:8090/kafkacruisecontrol", CruiseControlURLFromKafkaCluster(cluster))
	cluster.Spec.CruiseControlConfig.CruiseControlEndpoint = "my-cc:1234"
	require.Equal(t, "http://my-cc:1234/kafkacruisecontrol", CruiseControlURLFromKafkaCluster(cluster))
}

type neverAnswers struct{}

func (neverAnswers) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// One operator serves many clusters, so a Cruise Control that hangs must not stop it for longer than this.
func TestCruiseControlThatNeverAnswers(t *testing.T) {
	const noLimit = time.Hour
	testCases := map[string]struct {
		request func(context.Context, *cruiseControlScaler) error
		want    time.Duration
	}{
		"state": {func(ctx context.Context, cc *cruiseControlScaler) error {
			_, err := cc.Status(ctx)
			return err
		}, 30 * time.Second},
		"tasks": {func(ctx context.Context, cc *cruiseControlScaler) error {
			_, err := cc.UserTasks(ctx, "id")
			return err
		}, 30 * time.Second},
		"forget removed brokers": {func(ctx context.Context, cc *cruiseControlScaler) error {
			return cc.DropRecentlyRemovedBrokers(ctx, "1")
		}, 30 * time.Second},
		"stop": {func(ctx context.Context, cc *cruiseControlScaler) error {
			_, err := cc.StopExecution(ctx)
			return err
		}, 30 * time.Second},
		"log dirs": {func(ctx context.Context, cc *cruiseControlScaler) error {
			_, err := cc.LogDirsByBroker(ctx)
			return err
		}, 2 * time.Minute},
		"brokers": {func(ctx context.Context, cc *cruiseControlScaler) error {
			_, err := cc.BrokersWithState(ctx, KafkaBrokerAlive)
			return err
		}, 2 * time.Minute},
		// Cruise Control may already move data when the time is over.
		"add a broker": {func(ctx context.Context, cc *cruiseControlScaler) error {
			_, err := cc.AddBrokersWithParams(ctx, map[string]string{ParamBrokerID: "1"})
			return err
		}, noLimit},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cruiseControl, err := client.NewClient(&client.Config{HTTPClient: &http.Client{Transport: neverAnswers{}}})
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(t.Context(), noLimit)
				defer cancel()

				start := time.Now()
				require.ErrorIs(t, tc.request(ctx, &cruiseControlScaler{client: cruiseControl}), context.DeadlineExceeded)
				require.Equal(t, tc.want, time.Since(start))
			})
		})
	}
}
