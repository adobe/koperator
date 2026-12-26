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

package scale

import (
	"strings"

	"github.com/banzaicloud/koperator/pkg/util"
)

// A target is what a CruiseControlOperation acts on: a broker ID, or for a disk removal a disk target, which is
// "<broker ID>-<log dir>". A parameter holds a list of targets.

const targetSeparator, diskTargetSeparator = ",", "-"

// JoinTargets builds the value of a parameter.
func JoinTargets(targets []string) string {
	return strings.Join(targets, targetSeparator)
}

// SplitTargets reads the value of a parameter. An empty value gives one empty target.
func SplitTargets(parameter string) []string {
	return strings.Split(parameter, targetSeparator)
}

// LogDirOfMountPath returns the log dir that Kafka reports for a mount path: Kafka reports a single separator even
// when the mount path ends in a slash. Disk targets hold this form.
func LogDirOfMountPath(mountPath string) string {
	return util.StorageConfigKafkaMountPath(strings.TrimRight(mountPath, "/"))
}

// DiskTarget builds the target of one disk of a broker.
func DiskTarget(brokerID, logDir string) string {
	return brokerID + diskTargetSeparator + logDir
}

// CutDiskTarget splits a disk target. A broker ID alone is returned with found false. The log dir can contain "-".
func CutDiskTarget(target string) (brokerID, logDir string, found bool) {
	return strings.Cut(target, diskTargetSeparator)
}
