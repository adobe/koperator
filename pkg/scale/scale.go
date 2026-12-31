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

package scale

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"emperror.dev/errors"
	"github.com/banzaicloud/go-cruise-control/pkg/api"
	"github.com/banzaicloud/go-cruise-control/pkg/client"
	"github.com/banzaicloud/go-cruise-control/pkg/types"
	"github.com/go-logr/logr"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

const (
	// Constants for the Cruise Control operations parameters
	// Check for more details: https://github.com/linkedin/cruise-control/wiki/REST-APIs
	ParamBrokerID           = "brokerid"
	ParamExcludeDemoted     = "exclude_recently_demoted_brokers"
	ParamExcludeRemoved     = "exclude_recently_removed_brokers"
	ParamDestbrokerIDs      = "destination_broker_ids"
	ParamRebalanceDisk      = "rebalance_disk"
	ParamBrokerIDAndLogDirs = "brokerid_and_logdirs"
	// Cruise Control API returns NullPointerException when a broker storage capacity calculations are missing
	// from the Cruise Control configurations
	nullPointerExceptionErrString = "NullPointerException"
	// This error happens when the Cruise Control has not got enough information from the metrics yet
	notEnoughValidWindowsExceptionErrString = "NotEnoughValidWindowsException"
)

var newCruiseControlScaler = createNewDefaultCruiseControlScaler

func ScaleFactoryFn() func(ctx context.Context, kafkaCluster *v1beta1.KafkaCluster) (CruiseControlScaler, error) {
	return func(ctx context.Context, kafkaCluster *v1beta1.KafkaCluster) (CruiseControlScaler, error) {
		return NewCruiseControlScaler(ctx, CruiseControlURLFromKafkaCluster(kafkaCluster))
	}
}

func NewCruiseControlScaler(ctx context.Context, serverURL string) (CruiseControlScaler, error) {
	return newCruiseControlScaler(ctx, serverURL)
}

func createNewDefaultCruiseControlScaler(ctx context.Context, serverURL string) (CruiseControlScaler, error) {
	log := logr.FromContextOrDiscard(ctx).WithName("Scaler")

	cfg := &client.Config{
		ServerURL: serverURL,
		UserAgent: "koperator",
	}

	cruisecontrol, err := client.NewClient(cfg)
	if err != nil {
		log.Error(err, "creating Cruise Control client failed")
		return nil, err
	}
	return &cruiseControlScaler{
		log:    log,
		client: cruisecontrol,
	}, nil
}

type cruiseControlScaler struct {
	log    logr.Logger
	client *client.Client
}

var _ CruiseControlScaler = (*cruiseControlScaler)(nil)

// DropRecentlyRemovedBrokers removes the brokers from Cruise Control's list of recently removed brokers, so that it
// can move replicas to them again.
func (cc *cruiseControlScaler) DropRecentlyRemovedBrokers(ctx context.Context, brokerIDs ...string) error {
	ids := make([]int32, 0, len(brokerIDs))
	for _, brokerID := range brokerIDs {
		id, err := strconv.ParseInt(brokerID, 10, 32)
		if err != nil {
			return errors.WrapIfWithDetails(err, "invalid broker ID", "brokerID", brokerID)
		}
		ids = append(ids, int32(id))
	}
	_, err := cc.client.Admin(ctx, &api.AdminRequest{DropRecentlyRemovedBrokers: ids})
	return err
}

// Status returns a StatusTaskResult describing the internal state of Cruise Control.
func (cc *cruiseControlScaler) Status(ctx context.Context) (StatusTaskResult, error) {
	req := api.StateRequestWithDefaults()
	req.Verbose = true
	resp, err := cc.client.State(ctx, req)
	if err != nil {
		return StatusTaskResult{}, err
	}

	// if the execution takes too much time, then Cruise Control converts the request into async
	// and returns the taskID
	if resp.Result == nil {
		return StatusTaskResult{
			TaskResult: &Result{
				TaskID:             resp.TaskID,
				StartedAt:          resp.Date,
				ResponseStatusCode: resp.StatusCode,
				RequestURL:         resp.RequestURL,
				State:              v1beta1.CruiseControlTaskActive,
			},
		}, nil
	}

	status := convert(resp.Result)

	return StatusTaskResult{
		TaskResult: &Result{
			TaskID:             resp.TaskID,
			StartedAt:          resp.Date,
			ResponseStatusCode: resp.StatusCode,
			RequestURL:         resp.RequestURL,
			State:              v1beta1.CruiseControlTaskActive,
		},
		Status: &status,
		State:  resp.Result,
	}, nil
}

// StatusTask returns the latest state of the Status Cruise Control task.
func (cc *cruiseControlScaler) StatusTask(ctx context.Context, taskID string) (StatusTaskResult, error) {
	req := &api.UserTasksRequest{
		UserTaskIDs:         []string{taskID},
		FetchCompletedTasks: true,
	}

	resp, err := cc.client.UserTasks(ctx, req)
	if err != nil {
		return StatusTaskResult{}, err
	}

	//CC no longer has the info about the task, mark it as completed with error
	if len(resp.Result.UserTasks) == 0 {
		return StatusTaskResult{
			TaskResult: &Result{
				TaskID: taskID,
				State:  v1beta1.CruiseControlTaskCompletedWithError,
			},
		}, nil
	}

	if len(resp.Result.UserTasks) != 1 {
		return StatusTaskResult{}, fmt.Errorf(
			"could not get the Cruise Control state, expected the response for 1 task (%s), but got %d responses",
			taskID, len(resp.Result.UserTasks))
	}

	taskInfo := resp.Result.UserTasks[0]
	status := taskInfo.Status
	if status == types.UserTaskStatusCompleted {
		result := &types.StateResult{}
		if err = json.Unmarshal([]byte(taskInfo.OriginalResponse), result); err != nil {
			return StatusTaskResult{}, err
		}

		status := convert(result)

		return StatusTaskResult{
			TaskResult: &Result{
				TaskID:    taskInfo.UserTaskID,
				StartedAt: taskInfo.StartMs.UTC().String(),
				State:     v1beta1.CruiseControlUserTaskState(taskInfo.Status.String()),
			},
			Status: &status,
		}, nil
	}

	return StatusTaskResult{
		TaskResult: &Result{
			TaskID:    taskInfo.UserTaskID,
			StartedAt: taskInfo.StartMs.UTC().String(),
			State:     v1beta1.CruiseControlUserTaskState(taskInfo.Status.String()),
		},
	}, nil
}

func convert(result *types.StateResult) CruiseControlStatus {
	goalsReady := true
	if len(result.AnalyzerState.GoalReadiness) > 0 {
		for _, goal := range result.AnalyzerState.GoalReadiness {
			if goal.Status != types.GoalReadinessStatusReady {
				goalsReady = false
				break
			}
		}
	}

	status := CruiseControlStatus{
		MonitorReady:       result.MonitorState.State == types.MonitorStateRunning,
		ExecutorReady:      result.ExecutorState.State == types.ExecutorStateTypeNoTaskInProgress,
		AnalyzerReady:      result.AnalyzerState.IsProposalReady && goalsReady,
		ProposalReady:      result.AnalyzerState.IsProposalReady,
		GoalsReady:         goalsReady,
		MonitoredWindows:   result.MonitorState.NumMonitoredWindows,
		MonitoringCoverage: result.MonitorState.MonitoringCoveragePercentage,
	}
	return status
}

// IsReady returns true if the Analyzer and Monitor components of Cruise Control are in ready state.
func (cc *cruiseControlScaler) IsReady(ctx context.Context) bool {
	status, err := cc.Status(ctx)
	if err != nil || status.Status == nil {
		cc.log.Error(err, "could not get Cruise Control status")
		return false
	}
	cc.log.Info("cruise control readiness",
		"analyzer", status.Status.AnalyzerReady,
		"monitor", status.Status.MonitorReady,
		"executor", status.Status.ExecutorReady,
		"goals ready", status.Status.GoalsReady,
		"monitored windows", status.Status.MonitoredWindows,
		"monitoring coverage percentage", status.Status.MonitoringCoverage)
	return status.Status.IsReady()
}

// UserTasks returns list of Result describing User Tasks from Cruise Control for the provided task IDs.
func (cc *cruiseControlScaler) UserTasks(ctx context.Context, taskIDs ...string) ([]*Result, error) {
	req := &api.UserTasksRequest{
		UserTaskIDs: taskIDs,
	}

	resp, err := cc.client.UserTasks(ctx, req)
	if err != nil {
		return nil, err
	}

	results := make([]*Result, len(resp.Result.UserTasks))
	for idx, taskInfo := range resp.Result.UserTasks {
		results[idx] = &Result{
			TaskID:    taskInfo.UserTaskID,
			StartedAt: taskInfo.StartMs.UTC().String(),
			State:     v1beta1.CruiseControlUserTaskState(taskInfo.Status.String()),
		}
	}

	return results, nil
}

// parseBrokerIDtoSlice parses brokerIDs to int slice
func parseBrokerIDtoSlice(brokerid string) ([]int32, error) {
	var brokerIDIntSlice []int32
	splitBrokerIDs := strings.SplitSeq(brokerid, ",")
	for brokerID := range splitBrokerIDs {
		brokerIDint, err := strconv.ParseInt(brokerID, 10, 32)
		if err != nil {
			return nil, err
		}
		brokerIDIntSlice = append(brokerIDIntSlice, int32(brokerIDint))
	}
	return brokerIDIntSlice, nil
}

// setParams calls the setter of each parameter. It ignores parameters without a setter.
func setParams(params map[string]string, setters map[string]func(string) error) error {
	for param, value := range params {
		if set, ok := setters[param]; ok {
			if err := set(value); err != nil {
				return err
			}
		}
	}
	return nil
}

// setTo returns a setter that parses a value into field.
func setTo[T any](field *T, parse func(string) (T, error)) func(string) error {
	return func(value string) (err error) {
		*field, err = parse(value)
		return err
	}
}

// parseOptionalBool parses a parameter that Cruise Control defaults to true: only a pointer can send false.
func parseOptionalBool(value string) (*bool, error) {
	b, err := strconv.ParseBool(value)
	return new(b), err
}

// submittedTask returns the result of a request that starts a task in Cruise Control.
func submittedTask(resp types.GenericResponse, proposal *types.OptimizationResult, err error) (*Result, error) {
	result := &Result{
		TaskID:             resp.TaskID,
		StartedAt:          resp.Date,
		ResponseStatusCode: resp.StatusCode,
		RequestURL:         resp.RequestURL,
	}
	if err != nil {
		result.State, result.Err = v1beta1.CruiseControlTaskCompletedWithError, err
		return result, err
	}
	result.State, result.Result = v1beta1.CruiseControlTaskActive, proposal
	return result, nil
}

// AddBrokersWithParams requests Cruise Control to add the list of provided brokers to the Kafka cluster
// by reassigning partition replicas to them. The broker list and operation properties can be added
// with the use of the params argument.
func (cc *cruiseControlScaler) AddBrokersWithParams(ctx context.Context, params map[string]string) (*Result, error) {
	req := &api.AddBrokerRequest{
		AllowCapacityEstimation: true,
		DataFrom:                types.ProposalDataSourceValidWindows,
		UseReadyDefaultGoals:    true,
	}
	if err := setParams(params, map[string]func(string) error{
		ParamBrokerID:       setTo(&req.BrokerIDs, parseBrokerIDtoSlice),
		ParamExcludeDemoted: setTo(&req.ExcludeRecentlyDemotedBrokers, strconv.ParseBool),
		ParamExcludeRemoved: setTo(&req.ExcludeRecentlyRemovedBrokers, parseOptionalBool),
	}); err != nil {
		return nil, err
	}
	resp, err := cc.client.AddBroker(ctx, req)
	return submittedTask(resp.GenericResponse, resp.Result, err)
}

// StopExecution requests Cruise Control to stop running operation gracefully
func (cc *cruiseControlScaler) StopExecution(ctx context.Context) (*Result, error) {
	stopReq := &api.StopProposalExecutionRequest{}
	stopResp, err := cc.client.StopProposalExecution(ctx, stopReq)
	if err != nil {
		return &Result{
			TaskID:             stopResp.TaskID,
			StartedAt:          stopResp.Date,
			ResponseStatusCode: stopResp.StatusCode,
			RequestURL:         stopResp.RequestURL,
			State:              v1beta1.CruiseControlTaskCompletedWithError,
			Err:                err,
		}, err
	}

	return &Result{
		TaskID:    stopResp.TaskID,
		StartedAt: stopResp.Date,
		State:     v1beta1.CruiseControlTaskActive,
	}, nil
}

// RemoveBrokersWithParams requests Cruise Control to move all partition replicas off the brokers in params.
func (cc *cruiseControlScaler) RemoveBrokersWithParams(ctx context.Context, params map[string]string) (*Result, error) {
	req := &api.RemoveBrokerRequest{
		AllowCapacityEstimation: true,
		DataFrom:                types.ProposalDataSourceValidWindows,
		UseReadyDefaultGoals:    true,
	}
	if err := setParams(params, map[string]func(string) error{
		ParamBrokerID:       setTo(&req.BrokerIDs, parseBrokerIDtoSlice),
		ParamExcludeDemoted: setTo(&req.ExcludeRecentlyDemotedBrokers, strconv.ParseBool),
		ParamExcludeRemoved: setTo(&req.ExcludeRecentlyRemovedBrokers, parseOptionalBool),
	}); err != nil {
		return nil, err
	}
	resp, err := cc.client.RemoveBroker(ctx, req)
	return submittedTask(resp.GenericResponse, resp.Result, err)
}

// RebalanceWithParams requests Cruise Control to rebalance the brokers in params, or their disks.
func (cc *cruiseControlScaler) RebalanceWithParams(ctx context.Context, params map[string]string) (*Result, error) {
	req := &api.RebalanceRequest{
		AllowCapacityEstimation: true,
		DataFrom:                types.ProposalDataSourceValidWindows,
		UseReadyDefaultGoals:    true,
	}
	if err := setParams(params, map[string]func(string) error{
		ParamDestbrokerIDs:  setTo(&req.DestinationBrokerIDs, parseBrokerIDtoSlice),
		ParamRebalanceDisk:  setTo(&req.RebalanceDisk, strconv.ParseBool),
		ParamExcludeDemoted: setTo(&req.ExcludeRecentlyDemotedBrokers, strconv.ParseBool),
		ParamExcludeRemoved: setTo(&req.ExcludeRecentlyRemovedBrokers, parseOptionalBool),
	}); err != nil {
		return nil, err
	}
	resp, err := cc.client.Rebalance(ctx, req)
	return submittedTask(resp.GenericResponse, resp.Result, err)
}

// RemoveDisksWithParams requests Cruise Control to move all partition replicas off the disks in params.
func (cc *cruiseControlScaler) RemoveDisksWithParams(ctx context.Context, params map[string]string) (*Result, error) {
	req := &api.RemoveDisksRequest{}
	if err := setParams(params, map[string]func(string) error{
		ParamBrokerIDAndLogDirs: setTo(&req.BrokerIDAndLogDirs, parseBrokerIDsAndLogDirsToMap),
	}); err != nil {
		return nil, err
	}
	if len(req.BrokerIDAndLogDirs) == 0 {
		return &Result{State: v1beta1.CruiseControlTaskCompleted}, nil
	}
	resp, err := cc.client.RemoveDisks(ctx, req)
	return submittedTask(resp.GenericResponse, resp.Result, err)
}

func parseBrokerIDsAndLogDirsToMap(brokerIDsAndLogDirs string) (map[int32][]string, error) {
	// brokerIDsAndLogDirs format: brokerID1-logDir1,brokerID2-logDir2,brokerID1-logDir3
	brokerIDLogDirMap := make(map[int32][]string)

	if len(brokerIDsAndLogDirs) == 0 {
		return brokerIDLogDirMap, nil
	}

	for _, pair := range SplitTargets(brokerIDsAndLogDirs) {
		id, logDir, found := CutDiskTarget(pair)
		if !found {
			return nil, errors.New("invalid format for brokerIDsAndLogDirs")
		}

		brokerID, err := strconv.ParseInt(id, 10, 32)
		if err != nil {
			return nil, errors.New("invalid broker ID")
		}

		// Add logDir to the corresponding brokerID's list
		brokerIDLogDirMap[int32(brokerID)] = append(brokerIDLogDirMap[int32(brokerID)], logDir)
	}

	return brokerIDLogDirMap, nil
}

// BrokersWithState returns a list of IDs for Kafka brokers which are available in Cruise Control
// and have one of the expected states.
func (cc *cruiseControlScaler) BrokersWithState(ctx context.Context, states ...KafkaBrokerState) ([]string, error) {
	resp, err := cc.client.KafkaClusterLoad(ctx, api.KafkaClusterLoadRequestWithDefaults())
	if err != nil {
		switch {
		case strings.Contains(err.Error(), nullPointerExceptionErrString):
			err = errors.WrapIff(err, "could not get Kafka cluster load from Cruise Control because broker storage capacity calculation has not been finished yet")
		case strings.Contains(err.Error(), notEnoughValidWindowsExceptionErrString):
			err = errors.WrapIff(err, "could not get Kafka cluster load from Cruise Control because has not been collected enough data yet")
		default:
			err = errors.WrapIff(err, "getting Kafka cluster load from Cruise Control returned an error")
		}
		return nil, err
	}

	statesMap := kafkaBrokerStatesToMap(states...)
	brokersIDs := make([]string, 0, len(resp.Result.Brokers))
	for _, broker := range resp.Result.Brokers {
		if _, ok := statesMap[broker.BrokerState]; ok {
			brokerID := strconv.Itoa(int(broker.Broker))
			brokersIDs = append(brokersIDs, brokerID)
			cc.log.Info("Kafka broker is available in Cruise Control",
				"broker id", brokerID, "state", broker.BrokerState)
		}
	}
	return brokersIDs, nil
}

// PartitionReplicasByBroker returns the number of partition replicas for every broker in the Kafka cluster.
func (cc *cruiseControlScaler) PartitionReplicasByBroker(ctx context.Context) (map[string]int32, error) {
	resp, err := cc.client.KafkaClusterState(ctx, api.KafkaClusterStateRequestWithDefaults())
	if err != nil {
		return nil, err
	}
	return resp.Result.KafkaBrokerState.ReplicaCountByBrokerID, nil
}

// LogDirsByBroker returns the online and the offline log dirs of each broker.
func (cc *cruiseControlScaler) LogDirsByBroker(ctx context.Context) (map[string]map[LogDirState][]string, error) {
	resp, err := cc.client.KafkaClusterState(ctx, api.KafkaClusterStateRequestWithDefaults())
	if err != nil {
		cc.log.Error(err, "getting Kafka cluster state from Cruise Control returned an error")
		return nil, err
	}

	newLogDirsByBroker := func() map[LogDirState][]string {
		return map[LogDirState][]string{
			LogDirStateOnline:  {},
			LogDirStateOffline: {},
		}
	}

	logDirsByBrokers := make(map[string]map[LogDirState][]string)
	for broker, onlineLogDirs := range resp.Result.KafkaBrokerState.OnlineLogDirsByBrokerID {
		logDirsByBroker, ok := logDirsByBrokers[broker]
		if !ok || logDirsByBroker == nil {
			logDirsByBroker = newLogDirsByBroker()
		}
		logDirsByBroker[LogDirStateOnline] = onlineLogDirs
		logDirsByBrokers[broker] = logDirsByBroker
	}
	for broker, offlineLogDirs := range resp.Result.KafkaBrokerState.OfflineLogDirsByBrokerID {
		logDirsByBroker, ok := logDirsByBrokers[broker]
		if !ok || logDirsByBroker == nil {
			logDirsByBroker = newLogDirsByBroker()
		}
		logDirsByBroker[LogDirStateOffline] = offlineLogDirs
		logDirsByBrokers[broker] = logDirsByBroker
	}
	return logDirsByBrokers, nil
}
