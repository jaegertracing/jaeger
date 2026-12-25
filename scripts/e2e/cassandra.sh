#!/bin/bash

# Copyright (c) 2024 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

set -euxf -o pipefail

export CASSANDRA_USERNAME="cassandra"
export CASSANDRA_PASSWORD="cassandra"
success="false"
timeout=600

SKIP_APPLY_SCHEMA=${SKIP_APPLY_SCHEMA:-"false"}
export CASSANDRA_CREATE_SCHEMA=${SKIP_APPLY_SCHEMA}

usage() {
  echo $"Usage: $0 <cassandra_version> <schema_version> <storage_test>"
  echo "  storage_test: direct | e2e | compat"
  exit 1
}

check_arg() {
  if [ ! $# -eq 3 ]; then
    echo "ERROR: need exactly three arguments, <cassandra_version> <schema_version> <storage_test>"
    usage
  fi
}

setup_cassandra() {
  local compose_file=$1
  bash scripts/utils/retry.sh docker compose -f "$compose_file" pull
  docker compose -f "$compose_file" up -d
}

healthcheck_cassandra() {
  local cas_version=$1
  local container_name="cassandra-${cas_version}"
  # Each poll reads the health status that Docker last recorded and runs no check in the
  # container, so a short interval costs nothing. The interval bounds how long after the status
  # changes this loop notices.
  local wait_seconds=5
  # The deadline starts here and not with the script, because the build that runs before this
  # wait can take longer than the timeout on a slow runner.
  local end_time=$((SECONDS + timeout))

  while [ $SECONDS -lt $end_time ]; do
    status=$(docker inspect -f '{{ .State.Health.Status }}' "${container_name}")
    if [[ ${status} == "healthy" ]]; then
      echo "✅ $container_name is healthy"
      return 0
    fi
    echo "Waiting for $container_name to be healthy. Current status: $status"
    sleep $wait_seconds
  done

  echo "❌ ERROR: $container_name did not become healthy in time"
  exit 1
}

dump_logs() {
  local compose_file=$1
  echo "::group::🚧 🚧 🚧 Cassandra logs"
  docker compose -f "${compose_file}" logs
  echo "::endgroup::"
}

teardown_cassandra() {
  local compose_file=$1
   if [[ "$success" == "false" ]]; then
    dump_logs "${compose_file}"
  fi
  docker compose -f "$compose_file" down
}

apply_schema() {
  local image=cassandra-schema
  local schema_dir=internal/storage/v1/cassandra/
  local schema_version=$1
  local keyspace=$2
  local params=(
    --rm
    --env CQLSH_HOST=localhost
    --env CQLSH_PORT=9042
    --env "TEMPLATE=/cassandra-schema/${schema_version}.cql.tmpl"
    --env "KEYSPACE=${keyspace}"
    --env "CASSANDRA_USERNAME=${CASSANDRA_USERNAME}"
    --env "CASSANDRA_PASSWORD=${CASSANDRA_PASSWORD}"
    --network host
  )
  docker build -t ${image} ${schema_dir}
  docker run "${params[@]}" ${image}
}

run_integration_test() {
  local version=$1
  local major_version=${version%%.*}
  local schema_version=$2
  local storageTest=$3
  local primaryKeyspace="jaeger_v1_dc1"
  local archiveKeyspace="jaeger_v1_dc1_archive"
  local compose_file="docker-compose/cassandra/v$major_version/docker-compose.yaml"
  local build_target
  local test_target

  if [ "${storageTest}" = "direct" ]; then
    build_target=build-storage-integration-test
    test_target=storage-integration-test
  elif [ "${storageTest}" == "e2e" ]; then
    build_target=build-jaeger-v2-storage-integration-test
    test_target=jaeger-v2-storage-integration-test
  elif [ "${storageTest}" == "compat" ]; then
    build_target=build-jaeger-v2-storage-integration-test
    test_target=jaeger-v2-backward-compatibility-test
  else
    echo "Unknown storage_test value $storageTest. Valid options are direct, e2e or compat"
    exit 1
  fi

  setup_cassandra "${compose_file}"

  # shellcheck disable=SC2064
  trap "teardown_cassandra ${compose_file}" EXIT

  # The build runs before the wait for Cassandra, which takes a minute or two to start, so that
  # the two overlap. The test target then finds its packages in the Go build cache.
  make "${build_target}"

  healthcheck_cassandra "${major_version}"

  if [ "${SKIP_APPLY_SCHEMA}" = "false" ]; then
    apply_schema "$schema_version" "$primaryKeyspace"
    apply_schema "$schema_version" "$archiveKeyspace"
  fi

  STORAGE=cassandra make "${test_target}"
  success="true"
}


main() {
  check_arg "$@"

  echo "Executing integration test for $1 with schema $2.cql.tmpl"
  run_integration_test "$1" "$2" "$3"
}

main "$@"
