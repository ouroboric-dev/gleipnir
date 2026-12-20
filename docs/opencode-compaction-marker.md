---
title: "Spike LX-T16: does OpenCode's stream mark a compaction?"
status: accepted
date: 2026-12-17
style: reference
---

# Spike LX-T16: does OpenCode's stream mark a compaction?

Verdict: **a marker exists.** Observed on OpenCode 1.18.32 (the engine's pin), a local model, `opencode run --format json --thinking --auto`.

## What marks it

After each compaction the stream carries one `text` event whose part is flagged:

```json
{"type":"text","part":{"type":"text","synthetic":true,"metadata":{"compaction_continue":true},
 "text":"Continue if you have next steps, or stop and ask for clarification if you are unsure how to proceed."}}
```

Fields: `part.synthetic == true` and `part.metadata.compaction_continue == true`. A normal model text part has neither field. Real excerpt: `opencode/testdata/stream-compactions.jsonl` (lines 22, 40, 53, 62, 77, 92 and 107).

The order around one compaction is: `step_start`, `reasoning`, a `text` part with the summary (it starts `## Objective`, with sections such as `Important Details`), `step_finish` with `reason: "stop"`, then the synthetic `compaction_continue` text. The summary step looks like a closing answer (text, reason `stop`, no tool call): only the marker that follows it tells them apart. The marker belongs to the step before it, so a counter must look one event ahead, or count the marker and take back the turn of the step before it.

## Observed

- 7 markers and 7 `## Objective` summaries in one run; 8 `step_finish` with reason `stop`: 7 compactions and 1 true closing answer (the last event has no marker after it).
- The summary is not flagged itself: only the continue message is. The summary text is the part just before the marker.

## How it was run

- Model: `qwen4-35b-a3b` through `scripts/ygg-models.sh`, a scratch folder with 40 generated text files (about 9 KB each), the task: read twelve files one by one with the read tool and count a word in each.
- Config (OPENCODE_CONFIG_CONTENT, as the adapter's local config): provider `local` (`@ai-sdk/openai-compatible`), model `limit.context` 24000 and `limit.output` 4096, plus `"compaction":{"auto":true,"reserved":4000}` so that compaction comes sooner. The `compaction` key is not set by the adapter; with the adapter's real limits (100k) the same events are expected, but that was not run.
- OpenCode needed fresh `XDG_*` folders: the default state held a database it refused.

## Not verified

- A run with the adapter's own config and a 100k context (only a 24k context was run).
- That the marker is the same in other OpenCode versions, and with OpenRouter models (it comes from OpenCode, not the model, but only a local one was run).
- Whether OpenCode emits the marker when compaction ends with an error or a session cut off before the continue message.
- The fixture is cut: tool outputs are shortened to 300 characters and paths are rewritten to `/work`; every other field is as printed.
