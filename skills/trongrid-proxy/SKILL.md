---
name: trongrid-proxy
description: Fetch any data from the Tron blockchain through TronGrid with the `trongrid-proxy` CLI, which rotates many API keys so that requests do not hit rate limits. Use this skill whenever a task needs real on-chain Tron data — accounts, TRX and TRC20 (USDT) balances, transactions and receipts, transfer history of an address, blocks or block ranges, contract events, constant contract calls, energy and bandwidth, JSON-RPC — and especially for bulk exports, backfills and reconciliations over thousands of requests. Use it instead of curl against api.trongrid.io, and when someone hits TronGrid 429, "request rate exceeded" or "ApiKey not exists", wants to add or check TronGrid API keys, or needs a local TronGrid endpoint for an SDK. Triggers on "достань из тронгрида", "выгрузи транзакции по адресу", "посмотри баланс в tron", "последний блок", "проверь ключи trongrid". Not for Ethereum, BSC, Polygon, Arbitrum, Base and other EVM chains (use evm-proxy), for writing Go code against a Tron node (use gotron) or for signing transactions.
---

# trongrid-proxy

Tron only: `T...` addresses, TRX, TRC20, TronGrid. For Ethereum, BSC, Polygon, Arbitrum, Base and the
other EVM chains (`0x...` addresses, ETH, ERC-20, BEP-20) use the `evm-proxy` CLI and its skill
instead. When a task says only "USDT" or "the address", the address tells the chain: `T...` is Tron,
`0x...` is an EVM chain.

A CLI that sends any request to TronGrid with the user's API keys, moving to another key when one
is rate limited. You never handle the keys: do not read or print the config file, and do not add
`TRON-PRO-API-KEY` yourself.

Check that it is ready: `trongrid-proxy keys list` (exit code 0 and `total` above 0; keys are masked). If the command is missing, ask the user to install it:
`brew install sxwebdev/tap/trongrid-proxy` (no Go needed; once before it, `brew trust --tap sxwebdev/tap`),
or `go install github.com/sxwebdev/trongrid-proxy@latest`. If there are no keys,
ask the user to run `trongrid-proxy keys add` in their own terminal: it has a hidden prompt, so
the keys stay out of this conversation.

## Choose the command

| Task                                                 | Command                                      |
| ---------------------------------------------------- | -------------------------------------------- |
| one request                                          | `get PATH` or `post PATH -d JSON`            |
| a whole list from `/v1` (history, events)            | `get PATH --all`                             |
| many independent requests (blocks, txids, addresses) | `batch`                                      |
| whole lists of many addresses                        | `batch --all`                                |
| a script or SDK that wants a TronGrid URL            | `serve` (in the background)                  |

Do not loop over `get`/`post` in the shell: each call is a process that knows nothing of which keys
are limited. `batch` shares that between all its requests; 1000 blocks take about 12 seconds.

PATH starts with `/`. `-q name=value` adds a query parameter and is repeatable. `-d` takes JSON,
`@file`, or `-` for stdin.

```bash
trongrid-proxy post /wallet/getnowblock | jq .block_header.raw_data.number
trongrid-proxy post /wallet/getaccount -d '{"address":"T...","visible":true}'
trongrid-proxy post /wallet/gettransactioninfobyid -d '{"value":"<txid>"}'
trongrid-proxy post /wallet/getaccountresource -d '{"address":"T...","visible":true}'   # EnergyLimit, EnergyUsed
trongrid-proxy get /v1/accounts/T.../trc20/balance -q contract_address=TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t
```

Answers can be huge (a block is about 400 KB, a block's receipts about 140 KB), so send bulk output
to a file and look at it with `jq`, instead of printing it.

## Lists: `--all`

Prints the items of `data` one per line, following the pages to the end.

```bash
now=$(($(date +%s) * 1000))   # the last 24 hours
trongrid-proxy get /v1/accounts/T.../transactions/trc20 --all \
  -q contract_address=TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t -q only_confirmed=true \
  -q min_timestamp=$((now - 86400000)) -q max_timestamp=$now > history.jsonl
jq -c 'select(.type == "Transfer")' history.jsonl > transfers.jsonl
```

- `transactions/trc20` mixes `Approval` rows in with the transfers. Summing it without the filter
  above counts money that never moved.
- Newest first (`-q order_by=block_timestamp,asc` reverses it); both timestamp bounds are inclusive.
- Bound it with timestamps (milliseconds) or `--max-pages N`: a busy address or the USDT contract
  has practically endless history. The page size is 200 unless you pass a smaller `limit`; more
  than 200 is refused.
- If it stops early, a plain line on stderr names `-q fingerprint=...` (after `--max-pages` the exit
  code is 0). Repeat the same command with it, keeping
  all other parameters, and append to the file.

## Many requests: `batch`

JSONL in (stdin or `-f FILE`), JSONL out in the order of completion. Match results by `id`.

```bash
seq -f %.0f 70000000 70000999 |
  sed 's|.*|{"id":&,"path":"/wallet/gettransactioninfobyblocknum","body":{"num":&}}|' |
  trongrid-proxy batch -c 20 > infos.jsonl
```

`seq -f %.0f` matters: plain `seq` on macOS prints `7e+07`.

- Request: `path` (required), `body` (makes it a POST), `query` (object), `method`, `id` (any JSON,
  default: the line number).
- Result: `{"id":..,"status":200,"body":..}`, plus `"error":{"kind","message"}` when it failed.
- Exit code 6 means some lines failed. Keep the rest and repeat only those:
  `jq -c 'select(.error) | .id' infos.jsonl`.

For progress, `wc -l` the output file while it runs: there is a line per request.

### Whole lists of many addresses: `batch --all`

```bash
now=$(($(date +%s) * 1000))
jq -R -c --argjson from $((now - 86400000)) --argjson to $now '{id: ., path: "/v1/accounts/\(.)/transactions",
    query: {only_confirmed: true, min_timestamp: $from, max_timestamp: $to}}' addresses.txt |
  trongrid-proxy batch --all -c 8 > pages.jsonl
jq -c '.id as $address | .body.data[]? | {address: $address, tx: .}' pages.jsonl > txs.jsonl
jq -c 'select(.error or .fingerprint) | {id, fingerprint, error}' pages.jsonl   # what is missing
```

- One line per **page**, so an `id` repeats; the pages of one `id` are in order, newest first. An
  empty list is one line with `"data":[]`.
- Give every line its own `id` (the address): the transactions do not say whose list they are from.
- The notes on `--all` above hold: bound it with timestamps or `--max-pages N` (per list).
- A list is complete when its last line has neither `error` nor `fingerprint`. Otherwise repeat the
  same request with `"fingerprint"` added to `query` and append. Without a `fingerprint` in a failed
  line, repeat the request as it was; its failed line carries no data.

### Token transfers from receipts

For exact totals over a block range, take `gettransactioninfobyblocknum` as above and read `.log[]`:
`topics[0]` is `ddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef` (Transfer),
`topics[1]` and `topics[2]` end with the 20-byte sender and recipient, `data` is the amount in hex.
`address` is the token as 20 bytes of hex **without `41` or `0x`**: USDT is
`a614f803b6fd780986a42c78ec9c7f77e6ded13c`. With `"visible":true` in the body it is base58 instead.

A block without transactions and a block that does not exist both answer `[]`. To prove that nothing
is missing, compare the number of receipts with `/wallet/gettransactioncountbyblocknum`.

## Local endpoint: `serve`

`trongrid-proxy serve` listens on `http://127.0.0.1:8090` until stopped. It has no authentication,
so leave it on the loopback address.

## Errors

TronGrid's answer goes to stdout even when it is a refusal; the reason is one line of JSON on stderr:
`{"error":{"kind":"refused","message":"...","status":400}}`.

| Exit | Kind           | What to do                                                                   |
| ---- | -------------- | ---------------------------------------------------------------------------- |
| 1    | `usage`        | fix the command or the input                                                 |
| 2    | `refused`      | TronGrid rejected the request: read the message, retrying will not help      |
| 3    | `no_keys`      | tell the user; suggest `keys add` or `keys validate`                         |
| 4    | `rate_limited` | all keys are limited: wait, lower `-c`, or raise `--timeout`                 |
| 5    | `network`      | retry later; for `/wallet/broadcast*` first check if the transaction got in  |
| 6    | `partial`      | some requests of a batch failed                                              |

Global flags go before the command: `trongrid-proxy --timeout 5m batch ...`. Rate limits are waited
out within `--timeout` (1m for each request, page or batch line, not for the whole run), so do not add your own sleeps or retries.

`keys validate` **deletes** the keys TronGrid rejects. Run it only when the user asks; `--dry-run`
only reports. The previous config is kept next to it as `.bak`.

## What TronGrid answers with exit code 0 and still is not data

- An absent field means 0: no `EnergyLimit` in `getaccountresource` is no energy, `{"type":"ENERGY"}`
  in `frozenV2` is nothing staked.
- `{}` — not found: an unknown txid, a transaction not yet in a block, an address never activated.
- `{}` from `/wallet/getblockbylimitnext` — also a range over 100 blocks (`endNum` is exclusive).
- JSON-RPC failures: check `.error` in the body.
- A contract call that reverts: `triggerconstantcontract` still says `"result":true`; check
  `.result.message` or `.transaction.ret[0].ret == "FAILED"`. In a receipt check `.receipt.result`.

## Addresses and amounts

- `/wallet/*` takes hex addresses (`41...`) unless the body has `"visible":true`, which makes it
  base58 (`T...`) both ways. `/v1/*` takes base58.
- `/v1` events name addresses as `0x` + 20 bytes; the Tron hex form is `41` + those 20 bytes.
- Amounts are integers: TRX in SUN (1 TRX = 1,000,000), tokens in their own units (USDT: 6 decimals).
  Sum them in Python or with integers: `jq` loses precision above 2^53.
- `/walletsolidity/*` answers the same as `/wallet/*` but only from irreversible blocks, about 19
  behind.

The address parameter of a contract call is the 20 bytes padded to 32. From base58:

```bash
python3 -c 'import sys
n = 0
for c in sys.argv[1]: n = n*58 + "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz".index(c)
print(n.to_bytes(25, "big")[1:21].hex().zfill(64))' T...
```

The full list of endpoints is at https://developers.tron.network/reference.

## Other networks

`--url https://nile.trongrid.io` or `--url https://api.shasta.trongrid.io`, before the command.

EVM chains are not served here, even though TronGrid's `/jsonrpc` speaks the same JSON-RPC: for
them use `evm-proxy` (`evm-proxy rpc eth eth_blockNumber`).
