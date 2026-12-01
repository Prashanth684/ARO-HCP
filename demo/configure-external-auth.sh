#!/usr/bin/env bash
# Configure console login using an existing Entra app. This script:
# - reads the personal frontend and cluster identity from hcp-dev state;
# - creates external auth through that frontend (or reuses a matching resource);
# - writes the client secret directly to the hosted cluster and waits for ARM status.
# Resource/secret format adapted from test/e2e/external_auth_create.go.
set -euo pipefail

usage() {
  cat <<'HELP'
Usage: configure-external-auth.sh --state FILE --kubeconfig FILE \
  --issuer-url URL --client-id ID --secret-file FILE [--dry-run] [--recreate]

Use the hosted cluster's admin kubeconfig and an existing Entra app registration.
The secret file contains the app's secret VALUE, without a trailing newline.
--dry-run prints the request JSON without contacting the frontend or cluster.
--recreate deletes existing external auth and waits for removal before creating it.
           This interrupts external login; it does not delete the Entra app.
This configures console only and waits up to 30 minutes for ARM provisioning.
It does not create an app or grant RBAC.
HELP
}
die() { echo "external-auth: $*" >&2; exit 1; }

# 1. Read explicit inputs. No app discovery or credential creation is hidden here.
state='' kubeconfig='' issuer='' client_id='' secret_file='' dry_run=false recreate=false
while (($#)); do
  case "$1" in
    --dry-run) dry_run=true; shift; continue ;;
    --recreate) recreate=true; shift; continue ;;
    -h|--help) usage; exit 0 ;;
  esac
  (($# >= 2)) || die "missing value for $1"
  case "$1" in
    --state) state=$2 ;;
    --kubeconfig) kubeconfig=$2 ;;
    --issuer-url) issuer=$2 ;;
    --client-id) client_id=$2 ;;
    --secret-file) secret_file=$2 ;;
    *) die "unknown option: $1" ;;
  esac
  shift 2
done
[[ -n "$state" && -n "$issuer" && -n "$client_id" ]] || { usage >&2; exit 1; }
frontend=$(jq -er '.Frontend' "$state")
subscription=$(jq -er '.SubscriptionID' "$state")
group=$(jq -er '.ResourceGroup' "$state")
cluster=$(jq -er '.Cluster.ClusterName' "$state")
[[ "$frontend" =~ ^http://(localhost|127\.0\.0\.1):[0-9]+$ ]] || die 'expected a loopback personal frontend'
[[ "$issuer" == https://?* ]] || die 'issuer must be an HTTPS URL'
[[ $(jq -r '.Cleaned' "$state") != true ]] || die 'state is marked cleaned'

# 2. Build the console-only ARM request. jq safely quotes user-supplied values.
body=$(jq -n --arg issuer "$issuer" --arg client "$client_id" '{
  properties: {
    issuer: {url: $issuer, audiences: [$client]},
    claim: {mappings: {username: {claim: "sub", prefixPolicy: "Prefix", prefix: "oidc:"}}},
    clients: [{
      clientId: $client,
      component: {name: "console", authClientNamespace: "openshift-console"},
      type: "Confidential"
    }]
  }
}')
if "$dry_run"; then printf '%s\n' "$body"; exit 0; fi
[[ -n "$kubeconfig" && -s "$secret_file" ]] || die 'provide --kubeconfig and a nonempty --secret-file'
kube=(kubectl --kubeconfig="$kubeconfig" --request-timeout=30s)
[[ $("${kube[@]}" get authentication.config.openshift.io cluster -o jsonpath='{.spec.type}') == OIDC ]] || die 'target cluster must use OIDC'
url="$frontend/subscriptions/$subscription/resourceGroups/$group/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/$cluster/externalAuths/external-auth?api-version=2025-12-23-preview"
curl_args=(--silent --show-error --connect-timeout 10 --max-time 60)

# 3. Reuse existing settings unless explicitly asked to delete and recreate.
umask 077
response=$(mktemp)
trap 'rm -f -- "$response"' EXIT
code=$(curl "${curl_args[@]}" -o "$response" -w '%{http_code}' "$url")
if [[ "$code" == 200 ]] && "$recreate"; then
  echo 'Deleting existing external auth; external login will be interrupted...' >&2
  curl "${curl_args[@]}" --fail-with-body -X DELETE "$url"
  echo 'Waiting up to 30 minutes for deletion...' >&2
  deadline=$((SECONDS + 1800))
  while ((SECONDS < deadline)); do
    code=$(curl "${curl_args[@]}" -o "$response" -w '%{http_code}' "$url")
    case "$code" in
      404) break ;;
      200) sleep 10 ;;
      *) cat "$response" >&2; die "deletion status GET returned HTTP $code" ;;
    esac
  done
  [[ "$code" == 404 ]] || die 'timed out waiting for deletion; no create submitted'
fi
case "$code" in
  200)
    jq -e --arg issuer "$issuer" --arg client "$client_id" '
      .properties.issuer.url == $issuer and any(.properties.clients[]?;
        .clientId == $client and .type == "Confidential" and
        .component.name == "console" and .component.authClientNamespace == "openshift-console")
    ' "$response" >/dev/null || die 'existing external auth differs; refusing to replace it'
    echo 'Reusing existing external auth.' >&2 ;;
  404)
    # ARM normally adds these headers. Direct personal-frontend requests must
    # supply them, as armSystemDataPolicy in test/util/framework/azure_client_policies.go does.
    system_data=$(jq -cn --arg now "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
      '{createdBy:"hcp-dev",createdByType:"Application",createdAt:$now}')
    echo 'Submitting external-auth configuration...' >&2
    # Cosmos hides soft-deleted documents from GET before their 30-second TTL
    # expires. During recreation the same ID may temporarily conflict on PUT.
    # See internal/database/cosmosstorage/cosmosstorageutils/crud_helpers.go.
    for attempt in 1 2 3; do
      code=$(curl "${curl_args[@]}" -o "$response" -w '%{http_code}' -X PUT "$url" \
        -H 'Content-Type: application/json' \
        -H "X-Ms-Arm-Resource-System-Data: $system_data" \
        -H 'X-Ms-Identity-Url: https://dummyhost.identity.azure.net' \
        --data-binary "$body")
      case "$code" in
        200|201|202) cat "$response"; printf '\n'; break ;;
        409)
          if "$recreate" && ((attempt < 3)); then
            echo "Create returned 409; waiting 30 seconds before retry ($attempt/2)..." >&2
            sleep 30
            continue
          fi ;;
      esac
      cat "$response" >&2
      die "external-auth PUT returned HTTP $code after $attempt attempt(s)"
    done ;;
  *) cat "$response" >&2; die "external-auth GET returned HTTP $code" ;;
esac

# 4. This is the customer-provided input secret, not the operator-generated
# openshift-console/console-oauth-config secret. Secret bytes never enter ARM JSON.
"${kube[@]}" -n openshift-config create secret generic external-auth-console-openshift-console \
  --from-file=clientSecret="$secret_file" --dry-run=client -o json |
  "${kube[@]}" apply -f -

# 5. Wait for the asynchronous ARM operation. Only print changes to avoid noise.
# Keep the GET command available if the script is interrupted or times out.
printf 'To check status independently:\n'
printf 'curl --fail-with-body -sS %q | jq .\n' "$url"
deadline=$((SECONDS + 1800))
previous=''
while ((SECONDS < deadline)); do
  if ! curl "${curl_args[@]}" --fail-with-body "$url" > "$response"; then
    cat "$response" >&2
    die 'status GET failed; server-side provisioning may continue'
  fi
  status=$(jq -er '.properties.provisioningState' "$response")
  if [[ "$status" != "$previous" ]]; then
    echo "Provisioning state: $status"
    previous=$status
  fi
  case "$status" in
    Succeeded) echo 'External auth provisioned. Check console availability separately.'; exit 0 ;;
    Failed|Canceled|Cancelled) cat "$response" >&2; die "provisioning ended: $status" ;;
  esac
  sleep 10
done
cat "$response" >&2
die 'timed out after 30 minutes; server-side provisioning may continue'
