#!/bin/bash
# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

# The ClickHouse text index tests of RFC 0005, Appendix A. The script runs every
# test on one ClickHouse image and prints each result under the test identifier
# that the appendix cites.
#
# Usage: ./run.sh > results.txt
#        CLICKHOUSE_IMAGE=clickhouse/clickhouse-server:26.8.52@sha256:5304fbd26be42d54d18413cb4f15c30c11cbd5e400e9ecb26f8f3c68502a855a ./run.sh > results.txt
#
# Every test runs in "clickhouse local" inside a container that Docker removes
# when the command ends. A process starts with no table, and no server runs.

set -u
cd "$(dirname "$0")"
IMAGE=${CLICKHOUSE_IMAGE:-clickhouse/clickhouse-server:26.3.77@sha256:87196df3ffd59b4dc2652951cca8f7e4ba11440e5a261964603bac49d6ddccdf}

echo "image: $IMAGE"

# text-index.sql creates its tables and runs T1 to T8 in one process.
docker run --rm -i "$IMAGE" clickhouse local < text-index.sql 2>&1

# Each line of statements.sql runs in its own process, because a statement that
# fails ends the process. A line prints its test identifier before the
# statement under test runs.
while read -r statements; do
  docker run --rm "$IMAGE" clickhouse local --query "$statements" < /dev/null 2>&1
done < statements.sql
