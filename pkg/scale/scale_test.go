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
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/banzaicloud/go-cruise-control/pkg/client"
	"github.com/stretchr/testify/require"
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
