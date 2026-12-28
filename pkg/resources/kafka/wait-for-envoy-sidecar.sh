#
# Copyright © 2022 Banzai Cloud
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
KAFKA_HOME=${KAFKA_HOME:-/opt/kafka}
WAIT_DIR=${WAIT_DIR:-/var/run/wait}

if [[ -n "$ENVOY_SIDECAR_STATUS" ]]; then
  COUNT=0
  MAXCOUNT=${1:-30}
  HEALTHYSTATUSCODE="200"
  while true; do
    COUNT=$(expr $COUNT + 1)
    SC=$(curl -s -o /dev/null -w "%{http_code}" http://localhost:15000/ready)
    echo "waiting for envoy proxy to come up";
    sleep 1;
    if [[ "$SC" == "$HEALTHYSTATUSCODE" || "$MAXCOUNT" == "$COUNT" ]]; then
      break
    fi
  done
fi
touch ${WAIT_DIR}/do-not-exit-yet

# A few necessary steps if we are in KRaft mode
if [[ -n "${CLUSTER_ID}" ]]; then
  # If the storage is already formatted (e.g. broker restarts), the kafka-storage.sh will skip formatting for that storage
  # thus we can safely run the storage format command regardless if the storage has been formatted or not
  echo "Formatting KRaft storage with cluster ID ${CLUSTER_ID}"

  # KRAFT_STORAGE_FORMAT_FLAG/KRAFT_ENFORCE_DYNAMIC_QUORUM are only set when this broker has opted
  # into a dynamic KRaft controller quorum (see DynamicKRaftControllerQuorum in
  # pkg/util/kafka/const.go). When unset, this is exactly today's static-quorum format command.
  FORMAT_ARGS=(--cluster-id="${CLUSTER_ID}" --ignore-formatted)
  if [[ -n "${KRAFT_STORAGE_FORMAT_FLAG}" ]]; then
    FORMAT_ARGS+=("${KRAFT_STORAGE_FORMAT_FLAG}")
  fi
  if [[ "${KRAFT_ENFORCE_DYNAMIC_QUORUM}" == "true" ]]; then
    # Fail the format instead of silently falling back to a static quorum (Kafka only forms a
    # dynamic quorum when controller.quorum.voters is absent from the config being formatted).
    FORMAT_ARGS+=(--feature kraft.version=1)
  fi
  echo "Running: kafka-storage.sh format ${FORMAT_ARGS[*]} -c /config/broker-config"
  ${KAFKA_HOME}/bin/kafka-storage.sh format "${FORMAT_ARGS[@]}" -c /config/broker-config

  # Adding or removing controller nodes to the Kafka cluster would trigger cluster rolling upgrade so all the nodes in the cluster are aware of the newly added/removed controllers.
  # When this happens, Kafka's local quorum state file would be outdated since it is static and the Kafka server can't be started with conflicting controllers info (compared to info stored in ConfigMap),
  # so we need to wipe out the local state files before starting the server so the information about the controller nodes is up-to-date with what is stored in ConfigMap
  # (Note: although we don't know if the server start-up is due to scaling up/down of the controller nodes, it is not harmful to remove the quorum state file before the server start-up process
  #  because the server will re-create the quorum state file after it starts up successfully)
  # This only applies to the legacy static quorum: dynamic quorum (KRAFT_STORAGE_FORMAT_FLAG set)
  # has no such config/disk conflict, since controller membership lives in the replicated
  # __cluster_metadata log rather than in the ConfigMap, so the wipe is skipped for those nodes.
  if [[ -z "${KRAFT_STORAGE_FORMAT_FLAG}" && -n "${LOG_DIRS}" ]]; then
    IFS=',' read -ra LOGS <<< "${LOG_DIRS}"
    for LOG in "${LOGS[@]}"; do
      QUORUM_STATE_FILE="${LOG}/kafka/__cluster_metadata-0/quorum-state"
      if [ -f "${QUORUM_STATE_FILE}" ]; then
          echo "Removing quorum-state file from \"${QUORUM_STATE_FILE}\""
          rm -f "${QUORUM_STATE_FILE}"
      fi
    done
  fi
fi

# Only the Kafka server starts the metrics exporter, so that the Kafka tools work in this container and KAFKA_OPTS stays
# free for the user. An empty JMX_EXPORTER_AGENT starts none.
#
# TODO: remove this check in 0.37. It is for users who had to put an exporter into their JVM options before 0.35. Kafka
# does not start with two, even on different ports. So look for one in all variables that can hold JVM options: by its
# name, or by its argument, which is [host:]port:file.
if env | grep -qE -- '-javaagent:[^ =]*(jmx.?(prometheus|exporter)|=([^ =]*:)?[0-9]+:)'; then
  echo "The JVM options already have a metrics exporter, so the operator does not add its own." \
    "It must use port 9020, which the operator and the health checks read." \
    "Move it to JMX_EXPORTER_AGENT: from 0.37 on, Kafka does not start with an exporter in the JVM options."
elif [[ -n "${JMX_EXPORTER_AGENT}" ]]; then
  export KAFKA_OPTS="-javaagent:${JMX_EXPORTER_AGENT} ${KAFKA_OPTS}"
fi
${KAFKA_HOME}/bin/kafka-server-start.sh /config/broker-config
KAFKA_EXIT=$?
rm ${WAIT_DIR}/do-not-exit-yet
# 143 = 128 + SIGTERM: controlled shutdown by koperator; not a Kafka crash.
if [ $KAFKA_EXIT -eq 143 ]; then
    exit 0
fi
exit $KAFKA_EXIT
