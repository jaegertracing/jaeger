#!/bin/bash

# Copyright (c) 2025 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

set -euxf -o pipefail

success="false"
timeout=600
end_time=$((SECONDS + timeout))

setup_clickhouse() {
    echo "Starting ClickHouse with $compose_file"
    bash scripts/utils/retry.sh docker compose -f "$compose_file" pull
    docker compose -f "$compose_file" up -d
}

# healthcheck_clickhouse waits for every container of the compose file, because the tests
# against a cluster create their databases on all of its nodes.
healthcheck_clickhouse() {
    local wait_seconds=10
    local statuses

    while [ $SECONDS -lt $end_time ]; do
        statuses=$(docker compose -f "$compose_file" ps --all --format '{{ .Name }}={{ .Health }}')
        if ! grep -qv '=healthy$' <<< "$statuses"; then
            echo "✅ ClickHouse is healthy: ${statuses//$'\n'/ }"
            return 0
        fi
        echo "Waiting for ClickHouse to be healthy. Current status: ${statuses//$'\n'/ }"
        sleep $wait_seconds
    done

    echo "❌ ERROR: ClickHouse did not become healthy in time"
    exit 1
}

dump_logs() {
    echo "::group::🚧 🚧 🚧 Clickhouse logs"
    docker compose -f "${compose_file}" logs
    echo "::endgroup::"
}

teardown_clickhouse() {
    if [[ "$success" == "false" ]]; then
        dump_logs "${compose_file}"
    fi
    docker compose -f "$compose_file" down
}

configure_clickhouse() {
    local clickhouse_version=$1
    local setup=$2
    if [[ "${setup}" == "single-node" ]]; then
        compose_file="docker-compose/clickhouse/docker-compose-${clickhouse_version}.yml"
    elif [[ "${setup}" == "distributed" ]]; then
        compose_file="docker-compose/clickhouse/docker-compose-cluster.yml"
        # The cluster takes its image from the single-node compose file of the same version, so
        # that the cluster adds no pin of its own.
        CLICKHOUSE_IMAGE=$(docker compose -f "docker-compose/clickhouse/docker-compose-${clickhouse_version}.yml" config --images)
        if [[ $(grep -c . <<< "$CLICKHOUSE_IMAGE") -ne 1 ]]; then
            echo "ERROR: Expected one image in docker-compose-${clickhouse_version}.yml, found: '${CLICKHOUSE_IMAGE}'"
            exit 1
        fi
        export CLICKHOUSE_IMAGE
        # The value must be the name that docker-compose/clickhouse/cluster.yaml gives the cluster
        # under remote_servers.
        export CLICKHOUSE_CLUSTER_NAME=jaeger_cluster
    else
        echo "ERROR: Invalid argument value setup=${setup}, expecting single-node or distributed"
        exit 1
    fi
    if [ ! -f "$compose_file" ]; then
        echo "ERROR: Compose file not found: $compose_file"
        exit 1
    fi
}

run_setup() {
    local clickhouse_version=$1
    local setup=$2
    configure_clickhouse "$clickhouse_version" "$setup"
    setup_clickhouse
    healthcheck_clickhouse
    if [[ -n "${GITHUB_ENV:-}" ]]; then
        if [[ -n "${CLICKHOUSE_IMAGE:-}" ]]; then
            echo "CLICKHOUSE_IMAGE=${CLICKHOUSE_IMAGE}" >> "$GITHUB_ENV"
        fi
        if [[ -n "${CLICKHOUSE_CLUSTER_NAME:-}" ]]; then
            echo "CLICKHOUSE_CLUSTER_NAME=${CLICKHOUSE_CLUSTER_NAME}" >> "$GITHUB_ENV"
        fi
    fi
}

run_teardown() {
    local clickhouse_version=$1
    local setup=$2
    configure_clickhouse "$clickhouse_version" "$setup"
    if [[ "${DUMP_LOGS:-false}" == "true" ]]; then
        dump_logs
    fi
    docker compose -f "$compose_file" down
}

run_integration_test() {
    local storage_test=$1
    local clickhouse_version=$2
    local setup=$3
    if [[ "${storage_test}" == "compat" && "${setup}" == "distributed" ]]; then
        # The compat test starts Jaeger with cmd/jaeger/config-clickhouse.yaml as it is. That
        # file has the table engine of a single node, and the cluster has no jaeger database
        # until a test creates one.
        echo "ERROR: storage_test=compat does not run with setup=distributed"
        exit 1
    fi
    configure_clickhouse "$clickhouse_version" "$setup"
    setup_clickhouse
    trap teardown_clickhouse EXIT
    healthcheck_clickhouse
    if [[ "${storage_test}" == "e2e" ]]; then
        STORAGE=clickhouse make jaeger-v2-storage-integration-test
    elif [[ "${storage_test}" == "compat" ]]; then
        STORAGE=clickhouse make jaeger-v2-backward-compatibility-test
    elif [[ "${storage_test}" == "direct" ]]; then
        STORAGE=clickhouse make storage-integration-test
    else
        echo "ERROR: Invalid argument value storage_test=${storage_test}, expecting direct, e2e or compat"
        exit 1
    fi
    success="true"
}

main() {
    if [ $# -lt 2 ] || [ $# -gt 3 ]; then
        echo "Usage: $0 <e2e|direct|compat|setup|teardown> <lts-march|lts-august> [single-node|distributed]"
        exit 1
    fi
    local storage_test=$1
    local clickhouse_version=$2
    local setup=${3:-single-node}
    if [[ "${storage_test}" == "setup" ]]; then
        echo "Setting up ClickHouse (${clickhouse_version}, ${setup})"
        run_setup "${clickhouse_version}" "${setup}"
    elif [[ "${storage_test}" == "teardown" ]]; then
        echo "Tearing down ClickHouse (${clickhouse_version}, ${setup})"
        run_teardown "${clickhouse_version}" "${setup}"
    else
        echo "Executing ClickHouse ${storage_test} integration tests (${clickhouse_version}, ${setup})"
        run_integration_test "${storage_test}" "${clickhouse_version}" "${setup}"
    fi
}

main "$@"
