#!/bin/bash

set -xeuo pipefail

# Clean up any stale data from previous runs
rm -rf /var/lib/kafka/data*/*
rm -rf /tmp/kafka-logs/*

until test -f "/metrics/cruise-control-metrics-reporter.jar"; do
  >&2 echo "Waiting for bootstrap - sleeping"
  sleep 3
done

# The image does not read KAFKA_* variables. Pass each one as a broker setting: KAFKA_LOG_DIRS becomes log.dirs.
overrides=()
while IFS='=' read -r name value; do
  case "${name}" in
    KAFKA_HOME | KAFKA_VERSION | KAFKA_OPTS | KAFKA_*_OPTS) continue ;;
  esac
  key=${name#KAFKA_}
  key=${key,,}
  overrides+=(--override "${key//_/.}=${value}")
done < <(env | grep '^KAFKA_')

exec kafka-server-start.sh /opt/kafka/config/server.properties "${overrides[@]}"
