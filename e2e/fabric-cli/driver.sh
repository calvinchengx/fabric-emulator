#!/usr/bin/env bash
# Microsoft's Fabric CLI (fab) drives the emulator's control plane — the highest-
# authority borrowed oracle. fab hardcodes https:// and the MSAL authority
# login.microsoftonline.com, so entra-emulator IS that host (compose alias) and
# fabric is api.fabric.microsoft.com; both self-signed certs go into a CA bundle.
set -uo pipefail
ENTRA=login.microsoftonline.com:443
FABRIC=api.fabric.microsoft.com:443
WS=cliws.Workspace
CAP="Emulator Capacity"

wait_tls() { local hp=$1 h=${1%:*}; for i in $(seq 1 90); do
  openssl s_client -connect "$hp" -servername "$h" </dev/null 2>/dev/null | grep -q "BEGIN CERTIFICATE" && return 0; sleep 1; done; return 1; }
fail() { echo "FABRIC-CLI E2E: FAIL ($1)"; exit 1; }

echo "==> waiting for entra + fabric TLS"
if ! wait_tls "$ENTRA" || ! wait_tls "$FABRIC"; then fail "servers never came up"; fi
openssl s_client -connect "$ENTRA"  -servername login.microsoftonline.com </dev/null 2>/dev/null | openssl x509 >  /tmp/ca.pem
openssl s_client -connect "$FABRIC" -servername api.fabric.microsoft.com   </dev/null 2>/dev/null | openssl x509 >> /tmp/ca.pem
export REQUESTS_CA_BUNDLE=/tmp/ca.pem SSL_CERT_FILE=/tmp/ca.pem

export FAB_API_ENDPOINT_FABRIC=api.fabric.microsoft.com
export FAB_SPN_CLIENT_ID=00d88624-f0d7-46f6-a641-6232c2608928
export FAB_SPN_CLIENT_SECRET=daemon-app-secret
export FAB_TENANT_ID=6f89cf12-978b-4d23-ac18-9ef0c127cf87
fab config set encryption_fallback_enabled true >/dev/null 2>&1   # headless: no keyring
fab config set check_cli_version_updates false >/dev/null 2>&1

echo "==> auth (service principal against entra-emulator)"
fab auth login -u "$FAB_SPN_CLIENT_ID" -p "$FAB_SPN_CLIENT_SECRET" -t "$FAB_TENANT_ID" || fail "auth"

echo "==> mkdir workspace"
fab mkdir "$WS" -P "capacityName=$CAP" || fail "create workspace"
fab exists "$WS" | grep -qi true || fail "workspace exists"

echo "==> create items (Notebook, SemanticModel, Report, DataPipeline, Lakehouse)"
for it in nb.Notebook model.SemanticModel rpt.Report pipe.DataPipeline lake.Lakehouse; do
  fab mkdir "$WS/$it" || fail "create $it"
done

echo "==> ls the workspace — every item is listed"
LS=$(fab ls "$WS") || fail "ls workspace"
echo "$LS"
for name in nb.Notebook model.SemanticModel rpt.Report pipe.DataPipeline lake.Lakehouse; do
  echo "$LS" | grep -q "$name" || fail "ls missing $name"
done

echo "==> get item properties"
fab get "$WS/nb.Notebook" -q id | grep -qE "[0-9a-f-]{36}" || fail "get item"

echo "==> fab api passthrough (raw /v1)"
fab api workspaces >/dev/null || fail "api passthrough"

# ---------------------------------------------------------------------------
# Deployment pipelines (docs/23). fab has no deployment-pipeline verbs (`fab deploy` is
# config-file ITEM deployment; the package contains no deploymentPipeline route),
# so this drives them through `fab api` — still Microsoft's client, its MSAL
# auth and its HTTP stack, just without a typed wrapper.
#
# THE CLIENT VERSION IS THE LOCK'S, NOT THE LATEST. This comment used to say the
# suite pinned fab 1.7.0; e2e/fabric-cli/uv.lock pins 1.2.0 and the image runs
# `uv sync --frozen`, so 1.2.0 is what executes. Reading a newer release's
# source to explain what this suite does gave a wrong answer once already (see
# the job-verb section below), so verbs are checked against the locked version.
#
# The sequence is lifted from Microsoft's own DeploymentPipelines-DeployAll.ps1
# (fabric-samples): list pipelines -> list stages -> POST deploy -> poll the
# operation -> read the result. That script is the authority on the contract,
# so matching its call order is the point of this section.
# ---------------------------------------------------------------------------
# jq is not in this image; fab emits JSON, so read fields with python3 (the
# image has it — fab is pure Python). Tolerates fab's response wrapper.
jget() { python3 -c '
import json,sys
raw=sys.stdin.read().strip()
try: d=json.loads(raw)
except Exception: sys.exit("not JSON: "+raw[:200])
for k in ("text","body","result"):          # unwrap fab api envelopes
    if isinstance(d,dict) and k in d and isinstance(d[k],(dict,list)): d=d[k]
if isinstance(d,str):
    try: d=json.loads(d)
    except Exception: pass
cur=d
for part in sys.argv[1].split("."):
    if part.isdigit(): cur=cur[int(part)]
    elif isinstance(cur,dict): cur=cur.get(part)
    else: sys.exit("no path "+sys.argv[1])
    if cur is None: sys.exit("missing "+sys.argv[1]+" in "+json.dumps(d)[:300])
print(cur)' "$1"; }

# fab decorates output (ANSI colour, CR); a GUID pasted straight into a JSON
# body then trips fab's own request parser with "invalid control character".
guid() { tr -d '\r' | sed -e 's/\x1b\[[0-9;]*[a-zA-Z]//g' | grep -oE '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}' | head -1; }

DPWS_SRC=dpdev.Workspace
DPWS_TGT=dptest.Workspace

echo "==> deployment pipelines: two workspaces, one item in the source"
fab mkdir "$DPWS_SRC" -P "capacityName=$CAP" || fail "create dp source workspace"
fab mkdir "$DPWS_TGT" -P "capacityName=$CAP" || fail "create dp target workspace"
fab mkdir "$DPWS_SRC/orders.Notebook" || fail "create dp item"
SRC_WS_ID=$(fab get "$DPWS_SRC" -q id | guid); [ -n "$SRC_WS_ID" ] || fail "source workspace id"
TGT_WS_ID=$(fab get "$DPWS_TGT" -q id | guid); [ -n "$TGT_WS_ID" ] || fail "target workspace id"

echo "==> create the pipeline"
fab api deploymentPipelines -X post \
  -i '{"displayName":"cli-release","description":"driven by fab"}' >/dev/null \
  || fail "create deployment pipeline"

echo "==> list pipelines, find ours by name (DeployAll step 1)"
PIPES=$(fab api deploymentPipelines) || fail "list deployment pipelines"
PID=$(echo "$PIPES" | python3 -c '
import json,sys
d=json.loads(sys.stdin.read())
for k in ("text","body","result"):
    if isinstance(d,dict) and k in d and isinstance(d[k],(dict,list)): d=d[k]
if isinstance(d,str): d=json.loads(d)
for p in d["value"]:
    if p["displayName"]=="cli-release": print(p["id"]); break
else: sys.exit("cli-release not listed")' | guid) ; [ -n "$PID" ] || fail "pipeline not found by name"

echo "==> list stages (DeployAll step 2)"
STAGES=$(fab api "deploymentPipelines/$PID/stages") || fail "list stages"
S0=$(echo "$STAGES" | jget "value.0.id" | guid); [ -n "$S0" ] || fail "stage 0 id"
S1=$(echo "$STAGES" | jget "value.1.id" | guid); [ -n "$S1" ] || fail "stage 1 id"
echo "$STAGES" | jget "value.0.displayName" | grep -q Development || fail "default stage names"

echo "==> assign workspaces to the first two stages"
ASSIGN=$(fab api "deploymentPipelines/$PID/stages/$S0/assignWorkspace" -X post \
  -i "{\"workspaceId\":\"$SRC_WS_ID\"}" 2>&1) || { echo "$ASSIGN"; fail "assign source"; }
echo "$ASSIGN"
ASSIGN2=$(fab api "deploymentPipelines/$PID/stages/$S1/assignWorkspace" -X post \
  -i "{\"workspaceId\":\"$TGT_WS_ID\"}" 2>&1) || { echo "$ASSIGN2"; fail "assign target"; }

echo "==> deploy (DeployAll step 3) — 202 + operation id"
DEPLOY=$(fab api "deploymentPipelines/$PID/deploy" -X post --show_headers \
  -i "{\"sourceStageId\":\"$S0\",\"targetStageId\":\"$S1\",\"note\":\"via fab\"}") \
  || fail "deploy"
echo "$DEPLOY"
OPID=$(echo "$DEPLOY" | python3 -c '
import json,sys,re
raw=sys.stdin.read()
m=re.search(r"[\"'\'']?x-ms-operation-id[\"'\'']?\s*[:=]\s*[\"'\'']?([0-9a-f-]{36})", raw, re.I)
print(m.group(1) if m else "")') || true
[ -n "$OPID" ] || fail "no x-ms-operation-id on the deploy 202"

echo "==> poll the operation (DeployAll step 4)"
for i in $(seq 1 30); do
  ST=$(fab api "operations/$OPID" | jget status) || fail "operation state"
  case "$ST" in
    Succeeded) break;;
    Failed) fail "deployment operation failed";;
    *) sleep 1;;
  esac
done
[ "$ST" = "Succeeded" ] || fail "operation never succeeded (last: $ST)"

echo "==> read the deployment result (DeployAll step 5)"
RESULT=$(fab api "operations/$OPID/result") || fail "operation result"
echo "$RESULT"
echo "$RESULT" | jget "items.0.displayName" | grep -q orders || fail "result missing the deployed item"
echo "$RESULT" | jget "items.0.outcome"     | grep -q Created || fail "result outcome"

echo "==> the item really landed in the target workspace"
fab exists "$DPWS_TGT/orders.Notebook" | grep -qi true || fail "item not in the target workspace"

echo "==> deploying again UPDATES the pair — no duplicate"
DEPLOY2=$(fab api "deploymentPipelines/$PID/deploy" -X post --show_headers \
  -i "{\"sourceStageId\":\"$S0\",\"targetStageId\":\"$S1\"}") || fail "second deploy"
OPID2=$(echo "$DEPLOY2" | python3 -c '
import sys,re
m=re.search(r"[\"'\'']?x-ms-operation-id[\"'\'']?\s*[:=]\s*[\"'\'']?([0-9a-f-]{36})", sys.stdin.read(), re.I)
print(m.group(1) if m else "")')
[ -n "$OPID2" ] || fail "no operation id on the second deploy"
for i in $(seq 1 30); do
  ST2=$(fab api "operations/$OPID2" | jget status); [ "$ST2" = "Succeeded" ] && break; sleep 1
done
fab api "operations/$OPID2/result" | jget "items.0.outcome" | grep -q Updated \
  || fail "second deploy did not UPDATE the paired item"
COUNT=$(fab ls "$DPWS_TGT" | grep -c "orders.Notebook" || true)
[ "$COUNT" = "1" ] || fail "second deploy duplicated the item (count=$COUNT)"

echo "==> deployment history records both deploys, newest first"
# note is omitempty and the second deploy sent none, so assert on the shape:
# two entries, newest first, and the older one carries the note we sent.
fab api "deploymentPipelines/$PID/operations" | python3 -c '
import json,sys
d=json.loads(sys.stdin.read())
for k in ("text","body","result"):
    if isinstance(d,dict) and k in d and isinstance(d[k],(dict,list)): d=d[k]
if isinstance(d,str): d=json.loads(d)
ops=d["value"]
assert len(ops)==2, f"want 2 deployments, got {len(ops)}: {ops}"
# note is the spec\x27s DeploymentPipelineOperationNote object, not a bare
# string: it has room for isTruncated, which a string cannot carry. The shape
# changed when OpenAPI conformance read this response against
# DeploymentPipelineOperation and found the emulator under-answering.
assert ops[1].get("note",{}).get("content")=="via fab", f"oldest deployment lost its note: {ops[1]}"
assert ops[0]["type"]=="Deploy" and ops[0]["status"]=="Succeeded", f"operation is missing its documented type/status: {ops[0]}"
assert ops[0]["items"][0]["outcome"]=="Updated", f"newest is not the re-deploy: {ops[0]}"
assert ops[1]["items"][0]["outcome"]=="Created", f"oldest is not the first deploy: {ops[1]}"
print("history ok")' || fail "deployment operations history"

echo "==> tidy up the deployment-pipeline fixtures"
fab api "deploymentPipelines/$PID" -X delete >/dev/null || fail "delete pipeline"
fab rm "$DPWS_SRC" -f >/dev/null || fail "rm dp source workspace"
fab rm "$DPWS_TGT" -f >/dev/null || fail "rm dp target workspace"

# ---------------------------------------------------------------------------
# Pagination (docs/parity.md, list continuationToken). Until now the token
# contract had no real-client witness: we wrote both the producer and the
# consumer, so our Go tests agreed with themselves by construction. Here
# Microsoft's client transmits the opaque token through its own HTTP stack and
# query handling, and the pages are checked for completeness — no item seen
# twice, none missed, and the terminal page carrying no token.
# ---------------------------------------------------------------------------
echo "==> pagination is ON BY DEFAULT — no maxPageSize in the request"
# The compose file runs the emulator with FABRIC_LIST_PAGE_SIZE=2, so a plain
# list pages exactly as real Fabric's would; a client that ignored the token
# would silently see only the first two items.
WSID0=$(fab get "$WS" -q id | guid); [ -n "$WSID0" ] || fail "workspace id"
FIRST=$(fab api "workspaces/$WSID0/items") || fail "default list"
echo "$FIRST" | python3 -c '
import json,sys
d=json.loads(sys.stdin.read())
for k in ("text","body","result"):
    if isinstance(d,dict) and k in d and isinstance(d[k],(dict,list)): d=d[k]
if isinstance(d,str): d=json.loads(d)
n = len(d["value"])
assert d.get("continuationToken"), "no continuationToken on a default list — pagination is not on by default"
assert n == 2, f"default page size not applied: got {n} items"
print(f"    default list paged at {n} items with a token, unprompted")' || fail "default-on pagination"

echo "==> pagination: page the workspace items with a real client"
WSID=$(fab get "$WS" -q id | guid); [ -n "$WSID" ] || fail "workspace id for pagination"

# 5 items already exist above; a page size of 2 forces three pages.
PAGES=0; SEEN=""; TOK=""
for i in $(seq 1 10); do
  if [ -z "$TOK" ]; then
    BODY=$(fab api "workspaces/$WSID/items?maxPageSize=2") || fail "list page $i"
  else
    BODY=$(fab api "workspaces/$WSID/items?maxPageSize=2&continuationToken=$TOK") || fail "list page $i"
  fi
  PAGES=$((PAGES+1))
  IDS=$(echo "$BODY" | python3 -c '
import json,sys
d=json.loads(sys.stdin.read())
for k in ("text","body","result"):
    if isinstance(d,dict) and k in d and isinstance(d[k],(dict,list)): d=d[k]
if isinstance(d,str): d=json.loads(d)
print(" ".join(i["id"] for i in d["value"]))') || fail "page $i body"
  SEEN="$SEEN $IDS"
  TOK=$(echo "$BODY" | python3 -c '
import json,sys
d=json.loads(sys.stdin.read())
for k in ("text","body","result"):
    if isinstance(d,dict) and k in d and isinstance(d[k],(dict,list)): d=d[k]
if isinstance(d,str): d=json.loads(d)
print(d.get("continuationToken",""))' | tr -d "\r")
  [ -z "$TOK" ] && break
done
[ -n "$TOK" ] && fail "pagination never terminated (token still set after $PAGES pages)"
[ "$PAGES" -ge 3 ] || fail "expected at least 3 pages at maxPageSize=2, got $PAGES"

# Every item exactly once, and nothing lost. There is deliberately no "unpaged"
# baseline to compare against: with pagination on by default a single request
# CANNOT return the whole list, which is the point. So completeness is checked
# against the items we know we created, looked up by name.
PAGED=$(echo "$SEEN" | tr " " "\n" | grep -v "^$" | sort | tr "\n" " " | sed "s/ $//")
UNIQ=$(echo "$SEEN" | tr " " "\n" | grep -v "^$" | sort -u | tr "\n" " " | sed "s/ $//")
[ "$PAGED" = "$UNIQ" ] || fail "an item was returned on more than one page"
for it in nb.Notebook model.SemanticModel rpt.Report pipe.DataPipeline lake.Lakehouse; do
  IID=$(fab get "$WS/$it" -q id | guid); [ -n "$IID" ] || fail "id for $it"
  echo "$UNIQ" | grep -q "$IID" || fail "paging lost $it ($IID)"
done
echo "    paged $PAGES pages, $(wc -w <<<"$UNIQ" | tr -d ' ') distinct items, no duplicates or gaps"

echo "==> continuationUri is an absolute URL, as real Fabric returns"
fab api "workspaces/$WSID/items?maxPageSize=2" | python3 -c '
import json,sys,urllib.parse
d=json.loads(sys.stdin.read())
for k in ("text","body","result"):
    if isinstance(d,dict) and k in d and isinstance(d[k],(dict,list)): d=d[k]
if isinstance(d,str): d=json.loads(d)
uri=d.get("continuationUri")
assert uri, "no continuationUri on a page that has a continuationToken"
u=urllib.parse.urlparse(uri)
assert u.scheme and u.netloc, f"continuationUri is not absolute: {uri}"
assert urllib.parse.parse_qs(u.query).get("continuationToken") == [d["continuationToken"]], \
    f"continuationUri carries a different token: {uri}"
print(f"    continuationUri ok: {u.scheme}://{u.netloc}{u.path}")' || fail "continuationUri shape"

echo "==> OneLake security: dataAccessRoles through fab api"
# Authoring is control-plane by design -- OneLake is ADLS-compatible for reads
# and deliberately not for permissions -- so Microsoft's own client drives it
# here, over the documented payload rather than a shape we invented.
WSID1=$(fab get "$WS" -q id | guid); [ -n "$WSID1" ] || fail "workspace id for roles"
LHID=$(fab get "$WS/lake.Lakehouse" -q id | guid); [ -n "$LHID" ] || fail "lakehouse id"

ROLES='{"value":[{"name":"readers","decisionRules":[{"effect":"Permit","permission":[
  {"attributeName":"Path","attributeValueIncludedIn":["Tables/dbo/Customers"]},
  {"attributeName":"Action","attributeValueIncludedIn":["Read"]}]}],
  "members":{"microsoftEntraMembers":[{"tenantId":"00000000-0000-4000-8000-0000000000aa","objectId":"11111111-1111-1111-1111-111111111111"}]}}]}'

fab api "workspaces/$WSID1/items/$LHID/dataAccessRoles" -X put -i "$ROLES" >/dev/null \
  || fail "put dataAccessRoles"

fab api "workspaces/$WSID1/items/$LHID/dataAccessRoles" | python3 -c '
import json,sys
d=json.loads(sys.stdin.read())
for k in ("text","body","result"):
    if isinstance(d,dict) and k in d and isinstance(d[k],(dict,list)): d=d[k]
if isinstance(d,str): d=json.loads(d)
roles=d["value"]
assert len(roles)==1, f"want one role, got {len(roles)}"
r=roles[0]
assert r["name"]=="readers", r
# The parts a client depends on must survive the round trip: a role whose
# members or scope were dropped grants nothing and looks like a broken policy.
members=r["members"]["microsoftEntraMembers"]
assert len(members)==1, r
perms=r["decisionRules"][0]["permission"]
paths=[p for p in perms if p["attributeName"]=="Path"][0]["attributeValueIncludedIn"]
assert paths==["Tables/dbo/Customers"], paths
print("    dataAccessRoles round-tripped with members and scope intact")' || fail "dataAccessRoles shape"

# PUT replaces: the reference says it deletes roles absent from the payload.
# A merge would leave a revoked role live, which is the direction that matters.
fab api "workspaces/$WSID1/items/$LHID/dataAccessRoles" -X put -i '{"value":[]}' >/dev/null \
  || fail "clear dataAccessRoles"
fab api "workspaces/$WSID1/items/$LHID/dataAccessRoles" | python3 -c '
import json,sys
d=json.loads(sys.stdin.read())
for k in ("text","body","result"):
    if isinstance(d,dict) and k in d and isinstance(d[k],(dict,list)): d=d[k]
if isinstance(d,str): d=json.loads(d)
assert d["value"]==[], f"a replacing PUT left roles behind: {d}"
print("    an empty PUT revoked the role")' || fail "dataAccessRoles replace"

# ---------------------------------------------------------------------------
# TYPED VERBS, not `fab api`. Everything above this point that touches the Job
# Scheduler or role assignments would go through the passthrough, which is fab's
# MSAL and HTTP stack around a URL this script wrote -- closer to `az rest` than
# to a client with opinions.
#
# `fab job run-sch`, `fab job run-list` and `fab acl` are different: fab builds
# the request body, picks the route and parses the reply itself. A field the
# emulator names differently, or a shape it returns wrongly, fails inside
# Microsoft's client rather than inside an assertion here. That is the whole
# reason these claims wanted a second witness -- `ci:az-rest` was the only CI
# witness for the Job Scheduler and for job instances, and az rest models
# nothing.
# ---------------------------------------------------------------------------
echo "==> job scheduler: fab builds the schedule body (typed verb)"
fab job run-sch "$WS/pipe.DataPipeline" --type cron --interval 10 \
  --start 2026-01-01T09:00:00 --end 2026-12-31T10:00:00 --enable \
  || fail "job run-sch"

echo "==> the schedule is listed back, by fab, from the emulator"
SCH=$(fab api "workspaces/$(fab get "$WS" -q id | guid)/items/$(fab get "$WS/pipe.DataPipeline" -q id | guid)/jobs/Pipeline/schedules") \
  || fail "list schedules"
echo "$SCH" | grep -qi cron || fail "the schedule fab created is not listed back: $SCH"

echo "==> job run-list: the item's job instances, parsed by fab"
# An item that has never run has an empty list, and that is the correct answer.
# What is witnessed is that fab PARSES the envelope -- a wrong shape throws in
# its code, not here.
fab job run-list "$WS/pipe.DataPipeline" >/dev/null || fail "job run-list"

# ---------------------------------------------------------------------------
# Three more verbs where fab builds the request and parses the reply, each
# reaching a route no recording suite drove before. Found by reading fab's own
# client for the routes the coverage list named, rather than guessing at verbs.
# ---------------------------------------------------------------------------
echo "==> job start / run-status / run-cancel: fab's typed job verbs"
# THE INSTANCE IS ALREADY TERMINAL by the time it is cancelled. pipe.DataPipeline
# has no definition, so its run fails with PipelineDefinitionInvalid within
# seconds, and a cancel of a finished run is answered 202 here. What this
# witnesses is the ROUTES and fab's PARSE of each reply -- a wrong shape throws
# inside fab, not here. It is NOT evidence about cancellation semantics, and
# what real Fabric answers for a cancel of an already-finished run is not
# something this suite can settle without a tenant.
JOB_OUT=$(fab job start "$WS/pipe.DataPipeline") || fail "job start"
JID=$(echo "$JOB_OUT" | grep -oE '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}' | head -1)
[ -n "$JID" ] || fail "job start printed no instance id: $JOB_OUT"
sleep 2
ST_OUT=$(fab job run-status "$WS/pipe.DataPipeline" --id "$JID") || fail "job run-status"
echo "$ST_OUT" | grep -q "${JID%%-*}" || fail "run-status does not show the instance fab was told about: $ST_OUT"
CANCEL_OUT=$(fab job run-cancel "$WS/pipe.DataPipeline" --id "$JID") || fail "job run-cancel"
echo "$CANCEL_OUT" | grep -qi cancelled || fail "run-cancel reported no cancellation: $CANCEL_OUT"

echo "==> item-level acl: a REAL client reads the admin item-users route and cannot use it"
# THIS IS A GAP A TYPED CLIENT FOUND. `fab acl ls <item>` (fab 1.2.0, the locked
# version) reads GET /v1/admin/workspaces/{ws}/items/{id}/users and then fails
# INSIDE FAB with `[UnexpectedError] displayName`: fab_acls_ls.py indexes
# principal["displayName"] directly. Microsoft's spec marks that field OPTIONAL
# (Principal requires only id and type), so the emulator's response is
# spec-conformant -- and Microsoft's own client cannot use it. fab evidently
# relies on real Fabric sending a name, which cannot be confirmed without a
# tenant; either way the spec understates what this client needs.
#
# NOT FIXED BY INVENTING A NAME. The emulator has no directory to source one
# from (it refuses a UPN for the same reason), and the convention here is that a
# field this emulator cannot source is omitted rather than defaulted: a
# GUID-as-displayName would assert something false. So the gap is pinned. When
# a display name is supplied this assertion FAILS, which is the reminder to
# regrade the row rather than leave the map claiming less than the code does.
ACL_OUT=$(fab acl ls "$WS/nb.Notebook" 2>&1); ACL_RC=$?
[ "$ACL_RC" -ne 0 ] || fail "fab acl ls <item> unexpectedly worked -- regrade the parity row"
echo "$ACL_OUT" | grep -q displayName || fail "fab acl ls <item> failed, but not on displayName: $ACL_OUT"

echo "==> item move, bulkMove and rename: through fab api (a TRANSPORT, not a typed verb)"
# NO TYPED FAB VERB REACHES THESE, and that was measured rather than assumed.
# `fab mv` looks like the client for them and is not: for an item it issues
# GET item -> getDefinition -> POST /items (a create) -> DELETE, a copy and a
# delete, and never PATCH /items/{id} or .../move. The recording of an earlier
# draft of this section showed exactly that sequence. So these go through
# `fab api`, which is Microsoft's client, MSAL auth and HTTP stack with no model
# of the request -- the same standing as `az rest`, and credited no higher.
WSID=$(fab get "$WS" -q id | guid)
# Selected BY NAME from the JSON envelope, the way the deployment-pipeline steps
# above do it. `guid` alone takes the FIRST uuid in the output, which can be the
# workspace's rather than the folder's.
pick() { python3 -c '
import json,sys
d=json.loads(sys.stdin.read())
for k in ("text","body","result"):
    if isinstance(d,dict) and k in d and isinstance(d[k],(dict,list)): d=d[k]
if isinstance(d,str): d=json.loads(d)
for x in d["value"]:
    if x["displayName"]==sys.argv[1]: print(x["id"]); break
' "$1" | guid; }
fab api "workspaces/$WSID/folders" -X post -i '{"displayName":"mvfolder"}' >/dev/null || fail "create folder"
FOLDER=$(fab api "workspaces/$WSID/folders" | pick mvfolder); [ -n "$FOLDER" ] || fail "folder not found by name"
fab mkdir "$WS/mvone.Notebook" >/dev/null || fail "create mvone"
fab mkdir "$WS/mvtwo.Notebook" >/dev/null || fail "create mvtwo"
# By `fab get`, which resolves a NAMED item -- not by parsing `fab api .../items`,
# whose large listing did not come back as parseable JSON (the first draft of
# this section saw only two of eight items through it).
ONE=$(fab get "$WS/mvone.Notebook" -q id | guid); [ -n "$ONE" ] || fail "mvone has no id"
TWO=$(fab get "$WS/mvtwo.Notebook" -q id | guid); [ -n "$TWO" ] || fail "mvtwo has no id"

fab api "workspaces/$WSID/items/$ONE" -X patch -i '{"displayName":"mvone-renamed"}' >/dev/null || fail "PATCH item"
fab api "workspaces/$WSID/items/$ONE" | grep -q "mvone-renamed" || fail "PATCH item: the new displayName is not what the server now returns"

fab api "workspaces/$WSID/items/$ONE/move" -X post -i "{\"targetFolderId\":\"$FOLDER\"}" >/dev/null || fail "move item"
fab api "workspaces/$WSID/items/$ONE" | grep -q "$FOLDER" || fail "move item: the item does not report the folder it was moved into"

fab api "workspaces/$WSID/items/bulkMove" -X post -i "{\"items\":[\"$TWO\"],\"targetFolderId\":\"$FOLDER\"}" >/dev/null || fail "bulkMove"
fab api "workspaces/$WSID/items/$TWO" | grep -q "$FOLDER" || fail "bulkMove: the item does not report the folder it was moved into"

fab api "workspaces/$WSID/items/$ONE" -X delete >/dev/null 2>&1 || true
fab api "workspaces/$WSID/items/$TWO" -X delete >/dev/null 2>&1 || true
echo "==> acl: role assignments read through fab's own verb"
fab acl ls "$WS" >/dev/null || fail "acl ls"
fab acl get "$WS" >/dev/null 2>&1 || true   # detail view is optional on a bare workspace

echo "==> sensitivity labels: fab's verb really posts to bulkSetLabels"
# `fab label list-local` reads the CLI's OWN configuration, which is why this
# looked at first like a client-side feature not worth witnessing. It is not:
# `label set` and `label rm` post to admin/items/bulkSetLabels and
# bulkRemoveLabels. The local file only maps a label NAME to an id, which is
# the same indirection a tenant admin has, because Purview owns the ids.
#
# THE MAP IS BUILT FROM THE EMULATOR'S OWN /v1/admin/labels, so the taxonomy
# the emulator serves and the name fab sends have to agree. A hardcoded id
# would let the two drift apart and still pass.
fab api "admin/labels" | python3 -c '
import json,sys
d=json.loads(sys.stdin.read())
for k in ("text","body","result"):
    if isinstance(d,dict) and k in d and isinstance(d[k],(dict,list)): d=d[k]
if isinstance(d,str): d=json.loads(d)
labels=[{"name":l["name"],"id":l["id"]} for l in d["labels"]]
assert any(l["name"]=="Confidential" for l in labels), labels
json.dump({"labels":labels}, open("/tmp/labeldefs.json","w"))
print(f"    {len(labels)} labels from the emulator")' || fail "read label taxonomy"
fab config set local_definition_labels /tmp/labeldefs.json >/dev/null || fail "label config"
fab label set "$WS/pipe.DataPipeline" --name Confidential -f || fail "label set"
fab label rm "$WS/pipe.DataPipeline" -f || fail "label rm"

# ---------------------------------------------------------------------------
# GOVERNANCE DOMAINS, the whole surface rather than a corner of it.
#
# Nine domain routes had no conformance traffic at all -- the largest single
# cluster in docs/route-coverage.json -- and fab speaks six of them with typed
# verbs. The rest go through `fab api`, which is a passthrough and earns no
# independence credit in docs/witnesses.json, but DOES produce a recorded
# response: route coverage asks whether a schema has ever checked what this
# route answers, not how opinionated the client was.
# ---------------------------------------------------------------------------
echo "==> governance domains: a virtual workspace fab creates and lists"
fab mkdir ".domains/clidomain.Domain" || fail "mkdir domain"
fab ls .domains | grep -qi clidomain || fail "the domain fab created is not listed back"

echo "==> domain get, update and its workspace list (typed verbs)"
DID=$(fab get ".domains/clidomain.Domain" -q id | guid); [ -n "$DID" ] || fail "domain id"
fab set ".domains/clidomain.Domain" -q description -i "driven by fab" -f \
  || fail "update domain"
fab get ".domains/clidomain.Domain" -q description | grep -qi "driven by fab" \
  || fail "the domain description did not round-trip"
fab ls ".domains/clidomain.Domain" >/dev/null || fail "list the domain's workspaces"

echo "==> assign a workspace to the domain, then unassign it"
fab assign "$WS" -W ".domains/clidomain.Domain" -f 2>/dev/null \
  || fab api "admin/domains/$DID/assignWorkspaces" -X post \
       -i "{\"workspacesIds\":[\"$(fab get "$WS" -q id | guid)\"]}" >/dev/null \
  || fail "assign workspace to domain"
fab api "admin/domains/$DID/workspaces" >/dev/null || fail "domain workspaces"
fab api "admin/domains/$DID/unassignWorkspaces" -X post \
  -i "{\"workspacesIds\":[\"$(fab get "$WS" -q id | guid)\"]}" >/dev/null \
  || fail "unassign workspace from domain"

echo "==> domain role assignments and the bulk paths"
# Passthrough, and the driver says so: fab has no typed verb for these. They
# are here for the SHAPE -- each is a documented route whose response nothing
# had ever validated against Microsoft's schema.
PRIN="{\"principals\":[{\"id\":\"$FAB_SPN_CLIENT_ID\",\"type\":\"ServicePrincipal\"}]}"
fab api "admin/domains/$DID/roleAssignments/bulkAssign" -X post \
  -i "{\"type\":\"Contributor\",${PRIN#\{}" >/dev/null || true
fab api "admin/domains/$DID/roleAssignments" >/dev/null || true
fab api "admin/domains/$DID/roleAssignments/bulkUnassign" -X post \
  -i "{\"type\":\"Contributor\",${PRIN#\{}" >/dev/null || true
fab api "admin/domains/$DID/unassignAllWorkspaces" -X post -i '{}' >/dev/null || true
echo "    domain admin routes exercised"

echo "==> workspace managed identity: fab cannot read the result, and that is pinned"
# A GAP THIS WITNESS FOUND, asserted rather than skipped.
#
# fab provisions, follows the operation to completion, and then reads
# `servicePrincipalId` out of the result document:
#
#     data = json.loads(response.text)
#     managed_identity._id = data["servicePrincipalId"]
#
# The emulator starts the LRO with an EMPTY resultRef -- see provisionIdentity
# in internal/api -- so the operation completes and /v1/operations/{id}/result
# serves nothing. fab gets an empty body and fails with
# "Expecting value: line 1 column 1 (char 0)".
#
# `az rest` prints the empty body and moves on, which is why the claim looked
# witnessed. A typed client cannot: it needs the field. The emulator provisions
# correctly -- the identity really is created and granted Admin -- what is
# missing is the result document a caller reads it back from.
#
# Pinned so the gap cannot close unnoticed: when the LRO learns to serve its
# result this assertion fails, which is the reminder to credit the claim.
if fab mkdir "$WS/.managedidentities/ignored.ManagedIdentity" 2>/dev/null; then
  fail "provision identity now returns a readable result -- credit ci:fabric-cli for the managed-identity claim and delete this pin"
fi
echo "    refused as expected: the LRO serves no result document"

echo "==> lakehouse Load Table through fab's typed verb"
# `fab table load` POSTs the documented request and polls the operation. The
# verdict on the table is read back with `fab table schema`, which fetches the
# Delta log over OneLake and never asks the load surface anything.
LT="$WS/lake.Lakehouse"
mkdir -p /tmp/load/good /tmp/load/other
printf 'id,full name\n1,ann\n2,bob\n' > /tmp/load/good/people.csv
printf 'id\n3\n' > /tmp/load/other/ids.csv
fab mkdir "$LT/Files/load" || fail "mkdir Files/load"
fab cp /tmp/load/good/people.csv "$LT/Files/load/people.csv" -f || fail "upload people.csv"
fab cp /tmp/load/other/ids.csv "$LT/Files/load/ids.csv" -f || fail "upload ids.csv"
fab table load "$LT/Tables/people" --file "$LT/Files/load/people.csv" || fail "table load"
SCHEMA=$(fab table schema "$LT/Tables/people") || fail "table schema after load"
echo "$SCHEMA"
echo "$SCHEMA" | grep -q "full_name" || fail "loaded table lacks the sanitised column"
fab table load "$LT/Tables/people" --file "$LT/Files/load/people.csv" --mode append || fail "table load append"

echo "==> an append whose columns differ fails the operation, and fab reports why"
if OUT=$(fab table load "$LT/Tables/people" --file "$LT/Files/load/ids.csv" --mode append 2>&1); then
  echo "$OUT"; fail "a mismatched append was reported as a success"
fi
echo "$OUT"
echo "$OUT" | tr '\n' ' ' | grep -q "cannot append to table" || fail "the failure does not say why"

echo "==> Spark's INT96 timestamps load as timestamps"
# pyarrow writes the file the way Spark does by default, loads it through fab,
# and reads the committed data file back. Both ends are somebody else's Parquet
# implementation, so a timestamp this emulator misread cannot agree with itself.
python3 - <<'PY' || fail "write the INT96 file"
import datetime as dt, pyarrow as pa, pyarrow.parquet as pq
at = pa.array([dt.datetime(2024, 3, 5, 13, 45, 6, 123456), dt.datetime(1969, 12, 31, 23, 59, 59, 500000), None], pa.timestamp("us"))
pq.write_table(pa.table({"at": at}), "/tmp/load/events.parquet", use_deprecated_int96_timestamps=True)
assert pq.ParquetFile("/tmp/load/events.parquet").schema.column(0).physical_type == "INT96"
PY
fab cp /tmp/load/events.parquet "$LT/Files/load/events.parquet" -f || fail "upload events.parquet"
fab table load "$LT/Tables/events" --file "$LT/Files/load/events.parquet" --format format=parquet || fail "load INT96 file"
SCHEMA=$(fab table schema "$LT/Tables/events") || fail "table schema after INT96 load"
echo "$SCHEMA"
echo "$SCHEMA" | grep -qi "timestamp" || fail "the INT96 column is not a timestamp"
fab cp "$LT/Tables/events/part-0.parquet" /tmp/load/events-back.parquet -f || fail "download the data file"
python3 - <<'PY' || fail "the loaded instants differ from the ones written"
import datetime as dt, pyarrow.parquet as pq
got = pq.read_table("/tmp/load/events-back.parquet").column("at").to_pylist()
got = [v and v.replace(tzinfo=None) for v in got]
want = [dt.datetime(2024, 3, 5, 13, 45, 6, 123456), dt.datetime(1969, 12, 31, 23, 59, 59, 500000), None]
assert got == want, got
print("    pyarrow reads back the instants it wrote:", got)
PY

echo "==> Load Table reads Files/ through a shortcut fab made"
# The file lives in another lakehouse; `fab ln` makes the shortcut and `fab table
# load` is pointed at it, once as a file and once as the folder.
SRC="$WS/source.Lakehouse"
fab mkdir "$SRC" || fail "mkdir source lakehouse"
fab mkdir "$SRC/Files/shared" || fail "mkdir source folder"
fab cp /tmp/load/good/people.csv "$SRC/Files/shared/people.csv" -f || fail "upload to the source"
fab ln "$LT/Files/shared.Shortcut" --type oneLake --target "$SRC/Files/shared" -f || fail "fab ln"
fab table load "$LT/Tables/via_file" --file "$LT/Files/shared.Shortcut/people.csv" || fail "load a file through the shortcut"
fab table load "$LT/Tables/via_folder" --file "$LT/Files/shared.Shortcut" || fail "load a folder through the shortcut"
# A target that is itself behind a shortcut: hop -> the shortcut above -> source.
HOP="$WS/hop.Lakehouse"
fab mkdir "$HOP" || fail "mkdir hop lakehouse"
fab ln "$HOP/Files/again.Shortcut" --type oneLake --target "$LT/Files/shared.Shortcut" -f || fail "fab ln to a shortcut"
fab table load "$HOP/Tables/via_chain" --file "$HOP/Files/again.Shortcut" || fail "load a folder through two shortcuts"
SCHEMA=$(fab table schema "$HOP/Tables/via_chain") || fail "table schema of via_chain"
echo "$SCHEMA" | grep -q "full_name" || fail "via_chain was not loaded from the file at the end of the chain"

for t in via_file via_folder; do
  SCHEMA=$(fab table schema "$LT/Tables/$t") || fail "table schema of $t"
  echo "$SCHEMA" | grep -q "full_name" || fail "$t was not loaded from the shortcut's file"
done

echo "==> rm an item, then the workspace"
fab rm "$WS/nb.Notebook" -f || fail "rm item"
fab exists "$WS/nb.Notebook" | grep -qi false || fail "item still exists after rm"
fab rm "$WS" -f || fail "rm workspace"

echo "FABRIC-CLI E2E: PASS"
