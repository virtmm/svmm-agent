#!/usr/bin/env bash
# Starts several fake hosts that look like one real machine, and puts them in a cluster.
# For development: the fake hosts are processes of svmm-fake-agent; nothing is virtualized.
#
#   # 1. on a real host, capture what it reports (needs libvirt):
#   svmm-agent -dump-profile lab-host.json
#
#   # 2. start 3 fake hosts of that kind, connected to a server:
#   scripts/fake-cluster.sh start -p lab-host.json -n 3 -server lab.local:50051 \
#       -pki ~/svmm-pki -tls-server-name lab.local
#
#   # 3. make a cluster of them (needs an admin API token):
#   scripts/fake-cluster.sh cluster -api http://lab.local:4000 -token svmm_... -name demo -n 3
#
#   scripts/fake-cluster.sh status
#   scripts/fake-cluster.sh stop
#
# Options (start):  -p FILE profile (required)   -n N hosts (default 3)   -prefix NAME (default fake)
#                   -server ADDR (localhost:50051)   -insecure | -pki DIR (+ -tls-server-name NAME)
#                   -vms N VMs per host (default 2)   -bin FILE svmm-fake-agent (default bin/svmm-fake-agent)
#                   -odd I[:what] makes host I different, to see a refusal; what is `cpu` (an other CPU
#                   vendor) or `arch` (an other architecture); default cpu
# Options (all):    -dir DIR where pids and logs go (default /tmp/svmm-fake-cluster)
#
# With -pki, DIR must hold ca.crt and ca.key (see SVMM/scripts/dev-pki.sh); a certificate for each
# fake agent is made there (its common name is the agent id), the server's own is not touched.
set -euo pipefail

cmd=${1:-}
[ $# -gt 0 ] && shift
profile="" n=3 prefix=fake server=localhost:50051 insecure=0 pki="" tlsname="" vms=2
bin="$(cd "$(dirname "$0")/.." && pwd)/bin/svmm-fake-agent" dir=/tmp/svmm-fake-cluster
api="" token="" name="" odd=""

while [ $# -gt 0 ]; do
  case $1 in
    -p) profile=$2; shift 2 ;;
    -n) n=$2; shift 2 ;;
    -prefix) prefix=$2; shift 2 ;;
    -server) server=$2; shift 2 ;;
    -insecure) insecure=1; shift ;;
    -pki) pki=$2; shift 2 ;;
    -tls-server-name) tlsname=$2; shift 2 ;;
    -vms) vms=$2; shift 2 ;;
    -bin) bin=$2; shift 2 ;;
    -dir) dir=$2; shift 2 ;;
    -api) api=$2; shift 2 ;;
    -token) token=$2; shift 2 ;;
    -name) name=$2; shift 2 ;;
    -odd) odd=$2; shift 2 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
done

agent_id() { echo "svma-$prefix-$1"; }
host_uuid() { echo "$prefix-host-$1"; }

issue_cert() { # agent-id
  [ -f "$pki/$1.crt" ] && return
  [ -f "$pki/ca.key" ] || { echo "$pki/ca.key is missing: cannot make the certificate of $1" >&2; exit 1; }
  local ext; ext=$(mktemp)
  printf 'basicConstraints=CA:FALSE\nkeyUsage=digitalSignature\nextendedKeyUsage=clientAuth\n' >"$ext"
  (umask 077
   openssl ecparam -name prime256v1 -genkey -noout -out "$pki/$1.key"
   openssl req -new -key "$pki/$1.key" -subj "/CN=$1" -out "$pki/$1.csr"
   openssl x509 -req -in "$pki/$1.csr" -CA "$pki/ca.crt" -CAkey "$pki/ca.key" -CAcreateserial \
     -sha256 -days 825 -extfile "$ext" -out "$pki/$1.crt" 2>/dev/null
   rm -f "$pki/$1.csr" "$pki/ca.srl")
  rm -f "$ext"
  echo "issued $pki/$1.crt"
}

# A profile for host $1 with what -odd asks changed.
profile_for() {
  local i=$1 want=${odd%%:*} what=${odd#*:}
  [ "$odd" = "$want" ] && what=cpu
  if [ -n "$odd" ] && [ "$want" = "$i" ]; then
    local out="$dir/profile-$i.json"
    case $what in
      cpu) jq '.registration.host.cpu_model = "Odd Silicon 9000" | .registration.host.cpu_generation = "odd-1" | .registration.host.cpu_vendor = "OddCorp"' "$profile" >"$out" ;;
      arch) jq '.registration.capabilities.guest_architectures = ["aarch64"]' "$profile" >"$out" ;;
      *) echo "-odd: what is cpu or arch" >&2; exit 2 ;;
    esac
    echo "$out"
  else
    echo "$profile"
  fi
}

case $cmd in
  start)
    [ -n "$profile" ] || { echo "start needs -p PROFILE" >&2; exit 2; }
    [ -x "$bin" ] || { echo "$bin not found: run make build" >&2; exit 1; }
    mkdir -p "$dir"
    for i in $(seq 1 "$n"); do
      id=$(agent_id "$i")
      if [ -f "$dir/$id.pid" ] && kill -0 "$(cat "$dir/$id.pid")" 2>/dev/null; then
        echo "$id already runs"; continue
      fi
      args=(-server "$server" -agent-id "$id" -host-uuid "$(host_uuid "$i")" -hostname "$prefix-kvm$i"
            -vms "$vms" -profile "$(profile_for "$i")")
      if [ "$insecure" = 1 ]; then
        args+=(-insecure)
      else
        [ -n "$pki" ] || { echo "start needs -insecure or -pki DIR" >&2; exit 2; }
        issue_cert "$id"
        args+=(-tls-cert "$pki/$id.crt" -tls-key "$pki/$id.key" -tls-ca "$pki/ca.crt")
        [ -n "$tlsname" ] && args+=(-tls-server-name "$tlsname")
      fi
      nohup "$bin" "${args[@]}" >"$dir/$id.log" 2>&1 &
      echo $! >"$dir/$id.pid"
      echo "started $id (host $(host_uuid "$i"), pid $!)"
    done
    ;;
  stop)
    for f in "$dir"/*.pid; do
      [ -e "$f" ] || { echo "nothing runs"; exit 0; }
      pid=$(cat "$f")
      # SIGTERM: the agent says goodbye before it leaves.
      kill "$pid" 2>/dev/null && echo "stopped $(basename "$f" .pid)" || true
      rm -f "$f"
    done
    ;;
  status)
    for f in "$dir"/*.pid; do
      [ -e "$f" ] || { echo "nothing runs"; exit 0; }
      if kill -0 "$(cat "$f")" 2>/dev/null; then echo "$(basename "$f" .pid): running"; else echo "$(basename "$f" .pid): stopped"; fi
    done
    ;;
  cluster)
    [ -n "$api" ] && [ -n "$token" ] && [ -n "$name" ] || { echo "cluster needs -api URL -token TOKEN -name NAME" >&2; exit 2; }
    call() { curl -sk -H "Authorization: Bearer $token" -H 'Content-Type: application/json' "$@"; }
    id=$(call -X POST -d "{\"name\":\"$name\"}" "$api/api/v1/clusters" | jq -r '.cluster.id // empty')
    [ -n "$id" ] || { echo "could not create the cluster $name (does it exist?)" >&2; exit 1; }
    echo "cluster $name = $id"
    for i in $(seq 1 "$n"); do
      uuid=$(host_uuid "$i")
      for _ in $(seq 1 30); do
        [ "$(call -o /dev/null -w '%{http_code}' "$api/api/v1/hosts/$uuid")" = 200 ] && break
        sleep 2
      done
      resp=$(call -X PUT -d "{\"cluster_id\":\"$id\"}" "$api/api/v1/hosts/$uuid/cluster")
      if [ "$(echo "$resp" | jq -r '.error.code // empty')" = incompatible_host ]; then
        echo "$uuid REFUSED: $(echo "$resp" | jq -r '.error.differences[] | "\n    - " + .message')"
      else
        echo "$uuid joined; adopted $(echo "$resp" | jq -r '.adoption.adopted // 0') VM(s), held $(echo "$resp" | jq -r '.adoption.held | length // 0')"
      fi
    done
    echo "see $api/clusters/$id"
    ;;
  *)
    sed -n '2,24p' "$0" | sed 's/^# \{0,1\}//'
    exit 2
    ;;
esac
