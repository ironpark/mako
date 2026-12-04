# Mock ACP stdio agent

Build from the repository root with `go build -o /tmp/mockacp ./internal/app/daemon/testdata/mockacp`. Run its tests explicitly with `go test -race -count=1 ./internal/app/daemon/testdata/mockacp/...`.

Use `--mode v1-only`, `--mode v2` (default), or `--mode auto-v1-fallback`. The alias `--protocol` takes the same values. Both v1 modes reject a v2 probe with ACP error `-32022`. In fallback mode that process also refuses a subsequent v1 initialize, so the client must start a fresh child. A second successful initialize on an established connection is always an error.

| `--scenario` | Behavior |
| --- | --- |
| `stream-10k-deltas` | Writes 10,000 consecutive assistant chunks with one message ID. Each contains a five-digit index from `00000` through `09999`, then a newline. |
| `mid-turn-disconnect` | Writes `before-disconnect\n`, creates `--ready-file`, and waits for `--gate-file`. After the gate, it writes 1,025 chunks of 4,096 bytes each. Chunk `i` contains a four-digit index starting at `0000`, a colon, 4,090 ASCII `x` characters and a newline. The agent creates `--streamed-file` after the last write. Once the optional `--resume-file` exists, it writes `after-resume\n` and ends the turn. |
| `ask-permission` | Sends `session/request_permission` with `allow-once` and `reject-once` options. Creates `--asked-file` after the write and waits for the matching reply. The turn reports `selected:<optionId>` or `cancelled`. |
| `call-fs-read` | In v1, requests `fs/read_text_file` and echoes the returned content verbatim. |
| `call-fs-write` | In v1, requests `fs/write_text_file`, creates `--wrote-sent-file` after the write, and waits for the host response. Success produces `write ok`. A host error produces `error <code>: <message>`. |
| `slow-prompt-orphan` | Receives the prompt, creates `--ready-file`, and withholds its RPC result until `--gate-file` exists. Success produces `orphan complete`, including the normal v2 acknowledgment and idle update. Add `--prompt-error` for an orphan error result on either protocol. |
| `controls-and-commands` (default) | Advertises modes `ask` and `code`, models `model-alpha` and `model-beta`, and efforts `low` and `high`. The first value in each pair is the default. A prompt containing `/review` returns `review mode=<mode> model=<model> effort=<effort>`. V1 uses legacy `session/set_mode` and an available-commands notification. V2 advertises mode as a config option and includes commands in its new-session response. Both use `session/set_config_option` for model and effort. |

## Synchronizing a restart

Pass fresh, initially absent file paths for each run. The test creates `--gate-file` and `--resume-file`. The agent creates all other markers. Any scenario can take `--ready-file`, `--gate-file`, and `--done-file`. The gate is required for `mid-turn-disconnect` and `slow-prompt-orphan`. The done marker signals that the final wire message has been written.

For a disconnected burst, wait for the ready marker, stop the daemon and wait for detachment, then create the gate. Wait for the streamed marker before reattaching. Create the resume file after reattachment to finish the turn. For an orphan result, release the gate during detachment and wait for the done marker before restarting the daemon.

For an undelivered reverse request, stop the daemon at the ready marker and release the gate while detached. For a delivered request, the sent marker confirms the agent wrote to its pipe. Use a daemon-side delivery observation (such as the approval card or a blocked filesystem handler) to synchronize a crash after delivery.

## IDs, paths, and wire log

`--reverse-id` accepts a JSON string or integer. For example, shell arguments `--reverse-id 0` and `--reverse-id '"0"'` exercise different JSON-RPC IDs. The default is the string `mock-reverse`.

`--fs-path` defaults to `mockacp.txt` in the session working directory and also accepts absolute paths. `--fs-content` sets the write payload. Enable filesystem support on the v1 daemon client when exercising successful host reads and writes.

`--log-file` appends one JSON line per inbound request, notification, or reverse reply. Each line contains the wire envelope fields and the receiving process's numeric `pid`. Count entries with `method == "initialize"` per PID to check negotiation across restart. For interrupted writes, inspect the reply with the configured reverse ID and `error.code == -32000`.
