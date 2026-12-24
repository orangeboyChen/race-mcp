#!/usr/bin/env bash
set -euo pipefail
image=${1:?image required}
name="race-mcp-smoke-$RANDOM-$$"
cleanup() { docker rm -f "$name" >/dev/null 2>&1 || true; }
trap cleanup EXIT
docker run --detach --name "$name" -p 127.0.0.1::8080 \
  -e MCP_BEARER_TOKEN=synthetic-smoke-key -e SOURCE_ENABLED=false \
  -e DATABASE_URL='postgres://unused:unused@127.0.0.1:1/unused?connect_timeout=1' "$image" >/dev/null
port=$(docker port "$name" 8080/tcp | awk -F: '{print $NF}')
python3 - "$port" <<'PY'
import json, sys, time, urllib.request, urllib.error
origin = 'http://127.0.0.1:' + sys.argv[1]
for attempt in range(50):
    try:
        with urllib.request.urlopen(origin + '/healthz', timeout=1) as response:
            assert json.load(response)['status'] == 'ok'
        break
    except (OSError, ValueError):
        time.sleep(.2)
else:
    raise RuntimeError('image never became healthy')

def rpc(method, params, token='synthetic-smoke-key'):
    request = urllib.request.Request(origin + '/mcp', data=json.dumps({
        'jsonrpc': '2.0', 'id': 1, 'method': method, 'params': params,
    }).encode(), headers={
        'Content-Type': 'application/json', 'Accept': 'application/json, text/event-stream',
        'Authorization': 'Bearer ' + token,
    })
    return urllib.request.urlopen(request, timeout=5)

try:
    rpc('tools/list', {}, token='wrong')
    raise AssertionError('anonymous or wrong-key MCP request succeeded')
except urllib.error.HTTPError as error:
    assert error.code == 401
with rpc('initialize', {'protocolVersion':'2025-03-26','capabilities':{},'clientInfo':{'name':'smoke','version':'1'}}) as response:
    assert json.load(response)['result']['serverInfo']['name'] == 'race-mcp'
with rpc('tools/list', {}) as response:
    assert {tool['name'] for tool in json.load(response)['result']['tools']} == {
        'search_races','get_race',
    }
with rpc('tools/call', {'name':'search_races','arguments':{}}) as response:
    assert json.load(response)['result']['isError'] is True
print('Database-free API key mode, container health, bearer authentication, MCP discovery and disabled-provider behavior passed.')
PY
