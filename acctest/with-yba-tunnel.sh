#!/bin/sh
# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# with-yba-tunnel.sh [-s gcp|aws|azure] <command...> — run <command> with a
# tunnel up to each standing YBA. The VMs accept no direct ingress. The single
# owner of the tunnel constants and logic:
#
#            YBA API (VM:443)   SSH (VM:22, -s only)   carried by
#   gcp      127.0.0.1:9443     127.0.0.1:2222         IAP TCP forwarding
#   aws      127.0.0.1:9444     127.0.0.1:2223         EC2 Instance Connect Endpoint
#   azure    127.0.0.1:9445     127.0.0.1:2224         Azure Bastion
#
#   - `make acctest` / `make acctest-long` (CI and local, identically): opens
#     the API tunnels, waits for them, runs the tests, tears down. gcp is always
#     opened, aws and azure when the env has their fixture.
#   - `make -C acctest apply-<cloud>` / `destroy-<cloud>` pass -s <cloud>, which
#     opens that cloud's tunnel alone and adds the SSH leg for the
#     yba_installer. Ops on an existing stand hit the YBA API within seconds
#     (terraform configures the bootstrap provider during refresh, a one-shot
#     connection), so -s still waits for the API leg — but bounded, warning and
#     proceeding on timeout: on a first-ever apply nothing can answer until
#     terraform has created the VM and installed YBA, and that flow only reaches
#     the API after the install.
#
# The gcp API leg has two shapes. With the fixture SSH key in the env
# (YBA_SSH_PRIVATE_KEY_B64, set for test runs), it is an `ssh -L` forward
# carried over ONE IAP WebSocket (start-iap-tunnel --listen-on-stdin). The
# test suite spawns a fresh provider process per terraform command, each
# dialing new TCP connections; a per-connection IAP forward does a full relay
# handshake for every one, and under the burst when test packages rotate some
# handshakes fail — the client sees resets or, worse, black holes that eat
# the whole 20m go-test timeout. SSH multiplexes each connection as a channel
# on the established transport, so new connections never touch the relay.
# Without the key (fixture ops — on a first apply the keypair does not exist
# yet), the leg falls back to the per-connection forward, which the one-shot
# fixture flows never stress.
#
# The aws and azure legs always have the SSH shape: the AWS endpoint forwards SSH
# only. -s reads the VM's key from the terraform state, where the Makefile's
# ssh-key-% target puts it before the VM exists. AWS closes a tunnel after one
# hour at most; the retry loop then opens a new one, but a request in flight at
# that moment fails.
#
# Auth for aws and azure: test runs use the fixture's own access key and service
# principal from the env. -s uses the operator's logins (make -C acctest auth),
# because the fixture's identities may not exist yet.
#
# Auth for gcp: the fixture service account when TF_VAR_GCP_CREDENTIALS is set (test
# runs source acctest/env), inside an isolated CLOUDSDK_CONFIG so the caller's
# gcloud config and active account are never touched and no personal IAP grant
# is needed. Otherwise the ambient gcloud login (fixture ops, where the SA key
# may not exist yet), which needs roles/iap.tunnelResourceAccessor or owner.
#
# Each leg retries in a loop: survives IAP disconnects mid-run and comes up on
# its own once its target exists. If 127.0.0.1:9443 already answers, the test
# path execs straight through; duplicate legs elsewhere just fail to bind and
# idle harmlessly in their loop.
set -eu

# Constants match acctest/gcp/terraform.tfvars (prefix, gcp_project_id,
# gcp_region + "-a").
VM=tf-acctest-yba
PROJECT=byoc-dev
ZONE=us-west1-a

# acctest/aws/terraform.tfvars (aws_region, aws_profile).
AWS_VM_REGION=us-west-2
AWS_OPERATOR_PROFILE=byoc-dev
# acctest/azure/terraform.tfvars (azure_subscription_id, prefix).
AZURE_VM_SUBSCRIPTION=f4172720-99cc-408f-badd-cb6733e9e68d
AZURE_VM_RG=tf-acctest-rg
AZURE_BASTION=tf-acctest-bastion
# Local end of the Bastion tunnel that the azure SSH connection goes through.
AZURE_BASTION_PORT=2225

fixture=
if [ "${1:-}" = "-s" ]; then
  fixture=${2:-}
  case $fixture in
    gcp | aws | azure) ;;
    *)
      echo "usage: $0 [-s gcp|aws|azure] <command...>" >&2
      exit 2
      ;;
  esac
  shift 2
fi

if [ -n "$fixture" ]; then
  clouds=$fixture
else
  clouds=gcp
  [ -z "${AWS_YBA_SSH_PRIVATE_KEY_B64:-}" ] || clouds="$clouds aws"
  [ -z "${AZURE_YBA_SSH_PRIVATE_KEY_B64:-}" ] || clouds="$clouds azure"
fi

opens() { case " $clouds " in *" $1 "*) ;; *) return 1 ;; esac; }

api_port() {
  case $1 in
    gcp) echo 9443 ;;
    aws) echo 9444 ;;
    azure) echo 9445 ;;
  esac
}

# not_ready prints the clouds whose YBA does not answer yet.
not_ready() {
  for c in $clouds; do
    curl -sk -o /dev/null --max-time 2 "https://127.0.0.1:$(api_port "$c")/" || echo "$c"
  done
}
ready() { [ -z "$(not_ready)" ]; }

if [ -z "$fixture" ] && ready; then
  exec "$@"
fi

here=$(cd "$(dirname "$0")" && pwd)
umask 077
tmp=$(mktemp -d)
loop_pids=
cleanup() {
  # Kill each retry loop first (stops respawning), then the tunnel process it
  # recorded (ssh takes its ProxyCommand gcloud down with it).
  for p in $loop_pids; do kill "$p" 2>/dev/null || true; done
  for f in "$tmp"/leg-*.pid; do
    [ -f "$f" ] || continue
    # Children first: az is a wrapper script that does not pass the signal on.
    pkill -P "$(cat "$f")" 2>/dev/null || true
    kill "$(cat "$f")" 2>/dev/null || true
  done
  rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

if ! opens gcp; then
  :
elif [ -n "${TF_VAR_GCP_CREDENTIALS:-}" ]; then
  export CLOUDSDK_CONFIG="$tmp/gcloud"
  printf '%s' "$TF_VAR_GCP_CREDENTIALS" >"$tmp/sa.json"
  gcloud auth activate-service-account --key-file="$tmp/sa.json" --quiet
elif ! gcloud auth print-access-token >/dev/null 2>&1; then
  # Ambient path: fail fast with a remedy — an expired login otherwise
  # surfaces later as an opaque connection-refused from the tunnel.
  echo "with-yba-tunnel: no usable gcloud login - run: make -C acctest auth" >&2
  exit 1
fi

leg() { # leg <vm-port> <local-port>
  ( while :; do
      gcloud compute start-iap-tunnel "$VM" "$1" \
        --project="$PROJECT" --zone="$ZONE" \
        --local-host-port=localhost:"$2" >>"$tmp/leg-$1.log" 2>&1 &
      echo $! >"$tmp/leg-$1.pid"
      wait $! || true
      sleep 5
    done ) &
  loop_pids="$loop_pids $!"
}

# ssh_mux_leg <cloud> <user> <key-b64> <ssh args and destination...>
#
# The multiplexed API leg (see header). Host-key checking is off: the key file
# is written fresh each run, the cloud already authenticates the endpoint by IAM,
# and the API traffic inside is TLS anyway. ServerAlive* makes ssh exit when
# the relay goes quiet, so the retry loop replaces it within seconds;
# ExitOnForwardFailure covers the duplicate-listener case the same way a
# failed gcloud bind does.
ssh_mux_leg() {
  mux_port=$(api_port "$1")
  mux_name=$1-api
  mux_user=$2
  mux_key=$tmp/$1-ssh-key
  printf '%s' "$3" | base64 -d >"$mux_key"
  shift 3
  ( while :; do
      ssh -N \
        -i "$mux_key" \
        -l "$mux_user" \
        -o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=30 \
        -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no \
        -o ExitOnForwardFailure=yes \
        -o ServerAliveInterval=15 -o ServerAliveCountMax=3 \
        -L "127.0.0.1:$mux_port:127.0.0.1:443" \
        "$@" >>"$tmp/leg-$mux_name.log" 2>&1 &
      echo $! >"$tmp/leg-$mux_name.pid"
      wait $! || true
      sleep 5
    done ) &
  loop_pids="$loop_pids $!"
}

# vm_key <env-value> prints the VM's key: from the env in a test run, from the
# terraform state with -s.
vm_key() {
  if [ -z "$fixture" ]; then
    printf '%s' "$1"
  else
    terraform -chdir="$here/$fixture" output -raw yba_ssh_private_key_b64
  fi
}

gcp_legs() {
  if [ -n "${YBA_SSH_PRIVATE_KEY_B64:-}" ]; then
    ssh_mux_leg gcp "${YBA_SSH_USER:-yugabyte}" "$YBA_SSH_PRIVATE_KEY_B64" \
      -o ProxyCommand="gcloud compute start-iap-tunnel $VM 22 --listen-on-stdin --project=$PROJECT --zone=$ZONE" \
      "$VM"
  else
    leg 443 9443
  fi
  [ -z "$fixture" ] || leg 22 2222
}

aws_legs() {
  key=$(vm_key "${AWS_YBA_SSH_PRIVATE_KEY_B64:-}")
  if [ -z "$fixture" ]; then
    cat >"$tmp/aws-proxy.sh" <<'EOF'
unset AWS_PROFILE AWS_SESSION_TOKEN
export AWS_ACCESS_KEY_ID="$TF_VAR_AWS_ACCESS_KEY_ID"
export AWS_SECRET_ACCESS_KEY="$TF_VAR_AWS_SECRET_ACCESS_KEY"
EOF
  else
    cat >"$tmp/aws-proxy.sh" <<EOF
unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN
export AWS_PROFILE=$AWS_OPERATOR_PROFILE
EOF
  fi
  # A script, so that each reconnect finds the VM again: an apply may replace it.
  cat >>"$tmp/aws-proxy.sh" <<EOF
export AWS_REGION=$AWS_VM_REGION
id=\$(aws ec2 describe-instances --output text \\
  --filters Name=tag:Name,Values=$VM Name=instance-state-name,Values=running \\
  --query 'Reservations[0].Instances[0].InstanceId') || exit 1
exec aws ec2-instance-connect open-tunnel --instance-id "\$id"
EOF
  set -- -o ProxyCommand="sh '$tmp/aws-proxy.sh'" "$VM"
  [ -z "$fixture" ] || set -- -L 127.0.0.1:2223:127.0.0.1:22 "$@"
  ssh_mux_leg aws "${AWS_YBA_SSH_USER:-ec2-user}" "$key" "$@"
}

azure_legs() {
  key=$(vm_key "${AZURE_YBA_SSH_PRIVATE_KEY_B64:-}")
  # The bastion commands are an az extension. Keep it out of the isolated config
  # below, so that it is installed once.
  ext_dir=${AZURE_EXTENSION_DIR:-$HOME/.azure/cliextensions}
  az_config=${AZURE_CONFIG_DIR:-$HOME/.azure}
  if [ -z "$fixture" ]; then
    az_config=$tmp/azure
    printf '%s' "$TF_VAR_AZURE_CLIENT_SECRET" >"$tmp/azure-secret"
    AZURE_CONFIG_DIR=$az_config az login --service-principal --output none \
      --tenant "$TF_VAR_AZURE_TENANT_ID" --username "$TF_VAR_AZURE_CLIENT_ID" \
      --password "@$tmp/azure-secret"
  fi
  AZURE_CONFIG_DIR=$az_config AZURE_EXTENSION_DIR=$ext_dir \
    az extension show --name bastion --output none 2>/dev/null ||
    AZURE_CONFIG_DIR=$az_config AZURE_EXTENSION_DIR=$ext_dir \
      az extension add --name bastion --only-show-errors
  ( while :; do
      AZURE_CONFIG_DIR=$az_config AZURE_EXTENSION_DIR=$ext_dir \
        az network bastion tunnel --subscription "$AZURE_VM_SUBSCRIPTION" \
        --resource-group "$AZURE_VM_RG" --name "$AZURE_BASTION" \
        --target-resource-id "/subscriptions/$AZURE_VM_SUBSCRIPTION/resourceGroups/$AZURE_VM_RG/providers/Microsoft.Compute/virtualMachines/$VM" \
        --resource-port 22 --port "$AZURE_BASTION_PORT" \
        >>"$tmp/leg-azure-bastion.log" 2>&1 &
      echo $! >"$tmp/leg-azure-bastion.pid"
      wait $! || true
      sleep 5
    done ) &
  loop_pids="$loop_pids $!"
  set -- -p "$AZURE_BASTION_PORT" 127.0.0.1
  [ -z "$fixture" ] || set -- -L 127.0.0.1:2224:127.0.0.1:22 "$@"
  ssh_mux_leg azure "${AZURE_YBA_SSH_USER:-yugabyte}" "$key" "$@"
}

for cloud in $clouds; do
  "${cloud}_legs"
done

if [ -n "$fixture" ]; then
  for _ in $(seq 1 12); do
    if ready; then break; fi
    sleep 5
  done
  if ! ready; then
    echo "with-yba-tunnel: the $fixture YBA is not answering (fresh bootstrap?); proceeding" >&2
  fi
  rc=0
  "$@" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "with-yba-tunnel: command failed (rc=$rc); tunnel logs:" >&2
    cat "$tmp"/leg-*.log >&2 || true
  fi
  exit "$rc"
fi

for _ in $(seq 1 60); do
  if ready; then
    rc=0
    "$@" || rc=$?
    if [ "$rc" -ne 0 ]; then
      echo "with-yba-tunnel: command failed (rc=$rc); tunnel logs:" >&2
      cat "$tmp"/leg-*.log >&2 || true
    fi
    exit "$rc"
  fi
  sleep 2
done

echo "tunnel to the standing YBA did not become ready: $(not_ready | xargs)" >&2
cat "$tmp"/leg-*.log >&2
exit 1
