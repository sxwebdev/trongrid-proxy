# trongrid-proxy

Sends any request to [TronGrid](https://developers.tron.network/reference) with your API keys.
Every request takes the next key, round-robin over all of them. If that key is rate limited or
rejected, the same request is retried at once with the following one.

## Install

```bash
brew trust --tap sxwebdev/tap   # once
brew install sxwebdev/tap/trongrid-proxy
```

The formula installs the pre-built binary of the release, for macOS and Linux, on arm64 and
x86_64: Go is not needed. The archives for Windows and the others are on the
[releases](https://github.com/sxwebdev/trongrid-proxy/releases) page.

From source: `go install github.com/sxwebdev/trongrid-proxy@latest`, or `make install` in a checkout.

## Keys

```bash
trongrid-proxy keys add                    # asks for the keys: paste and press Enter
trongrid-proxy keys add < keys.txt         # or KEY1,KEY2 as arguments
trongrid-proxy keys list                   # config path and masked keys
trongrid-proxy keys remove KEY1
trongrid-proxy keys validate               # removes the keys TronGrid rejects
trongrid-proxy keys validate --dry-run     # only reports
```

Keys are separated by commas or new lines. The prompt hides them and keeps them out of the shell
history.

`validate` removes a key only when TronGrid answers 401 to it. A key that is rate limited or could
not be checked is reported as `unknown` and kept. The config before the removal is kept as
`config.yaml.bak`.

The config is `~/.config/trongrid-proxy/config.yaml` (`$XDG_CONFIG_HOME` is respected), mode 0600.
Another path: `--config` or `TRONGRID_PROXY_CONFIG`. The `keys` commands rewrite the file, so
comments in it are lost.

```yaml
keys:
  - 00000000-0000-0000-0000-000000000000
url: https://api.trongrid.io # optional; also --url, TRONGRID_PROXY_URL
rps: 10 # optional; requests per second with one key
```

## Requests

Try it: the number of the latest block.

```bash
trongrid-proxy post /wallet/getnowblock | jq .block_header.raw_data.number
```

Any other request:

```bash
trongrid-proxy get /v1/accounts/T.../transactions/trc20 -q limit=200 -q only_confirmed=true
trongrid-proxy post /wallet/getblockbynum -d '{"num":70000000}'
trongrid-proxy post /jsonrpc -d @request.json      # or -d - for stdin
```

All pages of a `/v1` list, one item per line:

```bash
trongrid-proxy get /v1/accounts/T.../transactions --all > txs.jsonl
```

When it stops early (`--max-pages N` or an error), stderr names the `-q fingerprint=...` to continue with.

## Many requests

`batch` reads one request per line and prints one result per line as they complete:

```bash
seq -f %.0f 70000000 70000999 |
  sed 's|.*|{"id":&,"path":"/wallet/gettransactioninfobyblocknum","body":{"num":&}}|' |
  trongrid-proxy batch -c 20 > infos.jsonl
```

| Input field | Meaning                                                  |
| ----------- | -------------------------------------------------------- |
| `path`      | required                                                 |
| `id`        | any JSON, returned in the result; default: line number   |
| `method`    | `GET` or `POST`; default: `POST` with a body, else `GET` |
| `query`     | object of query parameters                               |
| `body`      | JSON body                                                |

Result: `{"id":1,"status":200,"body":{...}}`, plus `"error":{"kind","message"}` when it failed.

All pages of many `/v1` lists, `--all` and optionally `--max-pages N` (of each list):

```bash
jq -R -c '{id: ., path: "/v1/accounts/\(.)/transactions"}' addresses.txt |
  trongrid-proxy batch --all > pages.jsonl
jq -c '.id as $address | .body.data[]? | {address: $address, txID}' pages.jsonl
```

There is one line per page, the pages of one list in their order. A list that stopped early has in
its last line the `"fingerprint"` to continue with: add it to the `query` of the same request.

## Proxy

```bash
trongrid-proxy serve                # http://127.0.0.1:8090
curl http://127.0.0.1:8090/wallet/getnowblock
```

Point any SDK or script at it instead of `https://api.trongrid.io`. There is no authentication:
anyone who can reach the address uses your keys.

## For scripts and agents

TronGrid's answer goes to stdout unchanged, also when it is a refusal. Errors go to stderr as one
line: `{"error":{"kind":"refused","message":"...","status":400}}`.

| Exit code | Kind           | Meaning                                                         |
| --------- | -------------- | --------------------------------------------------------------- |
| 0         |                | success                                                         |
| 1         | `usage`        | wrong command line, config or input                             |
| 2         | `refused`      | TronGrid refused the request (4xx, or `{"Error":...}` with 200) |
| 3         | `no_keys`      | no keys, or TronGrid rejected all of them                       |
| 4         | `rate_limited` | all keys are rate limited until the timeout                     |
| 5         | `network`      | TronGrid is unreachable or answers 5xx                          |
| 6         | `partial`      | some requests of a batch failed, or it was interrupted          |

Rate limits are waited out until `--timeout` (1m per request). Network errors and 5xx are tried
3 times, except for `/wallet/broadcast*`, which is never repeated after them.
