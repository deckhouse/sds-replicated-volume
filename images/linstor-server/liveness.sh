#!/bin/sh

# Copyright 2023 Flant JSC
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

# This is default linstor controller liveness probe
if ! curl --connect-timeout 3 --max-time 5 -sf http://localhost:9999/ > /dev/null; then
  exit 1
fi

# Standby controllers proxy the linstor client to the leader: a slow leader must not restart both replicas.
if [ -z "${K8S_AWAIT_ELECTION_IDENTITY:-}" ] || [ -z "${K8S_AWAIT_ELECTION_LOCK_NAMESPACE:-}" ] || [ -z "${K8S_AWAIT_ELECTION_LOCK_NAME:-}" ] || [ -z "${KUBERNETES_SERVICE_HOST:-}" ] || [ -z "${KUBERNETES_SERVICE_PORT:-}" ]; then
  exit 0
fi
token=$(cat /var/run/secrets/kubernetes.io/serviceaccount/token) || exit 0
lease=$(printf 'header = "Authorization: Bearer %s"\n' "$token" | curl -fsS --connect-timeout 2 --max-time 4 --cacert /var/run/secrets/kubernetes.io/serviceaccount/ca.crt --config - "https://${KUBERNETES_SERVICE_HOST}:${KUBERNETES_SERVICE_PORT}/apis/coordination.k8s.io/v1/namespaces/${K8S_AWAIT_ELECTION_LOCK_NAMESPACE}/leases/${K8S_AWAIT_ELECTION_LOCK_NAME}") || exit 0
holder=$(printf '%s' "$lease" | jq -er '.spec.holderIdentity | strings | select(length > 0)') || exit 0
if [ "$holder" != "$K8S_AWAIT_ELECTION_IDENTITY" ]; then
  exit 0
fi

# A new leader loads the database for minutes and a busy one answers slowly: an unavailable or slow API must not restart it.
# Each request is bounded so the whole probe stays under its 60 s timeout.
LINSTOR_REQUEST_TIMEOUT_SECONDS="${LINSTOR_REQUEST_TIMEOUT_SECONDS:-20}"
# Sometimes nodes can be shown as Online without established connection to them.
# This is a workaround for https://github.com/LINBIT/linstor-server/issues/331, https://github.com/LINBIT/linstor-server/issues/219
nodes=$(timeout "$LINSTOR_REQUEST_TIMEOUT_SECONDS" linstor -m --output-version=v1 node list) || exit 0
satellites=$(printf '%s' "$nodes" | jq -r '.[][] | select(.type == "SATELLITE" and .connection_status == "ONLINE").name' 2>/dev/null) || exit 0
if [ -z "$satellites" ]; then
  exit 0
fi

pools=$(timeout "$LINSTOR_REQUEST_TIMEOUT_SECONDS" linstor -m --output-version=v1 storage-pool list -s DfltDisklessStorPool -n $satellites) || exit 0
reports=$(printf '%s' "$pools" | jq -r '.[][].reports[]?.message' 2>/dev/null) || exit 0
if printf '%s\n' "$reports" | grep -q 'No active connection to satellite'; then
  exit 1
fi

# Check if there are symptoms of lost connection in linstor controller logs
if [ -f /var/log/linstor-controller/linstor-Controller.log ] && tail -n 1000 /var/log/linstor-controller/linstor-Controller.log | grep -q 'Target decrypted buffer is too small'; then
  exit 1
fi
exit 0
