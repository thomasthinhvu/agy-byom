---
name: agy-byom
description: Configure, monitor, and diagnose the local agy-byom gateway for custom BYOM/BYOK models, local LLMs, and ChatGPT subscriptions in Google Antigravity.
---

# agy-byom Agent Playbook

Use this skill when the user asks to configure third-party or local models in Antigravity, inspect gateway health, check cache hit rate / latency / routing, or troubleshoot `agy-byom`.

## 1. Read-Only Observability (MCP First)
When the `agy-byom-telemetry` MCP server is enabled, prefer its read-only tools first:
- `byom_status` — gateway uptime, endpoint, provider & circuit-breaker health, Antigravity sync state
- `byom_stats` — request totals, cache hit rate, TTFT/latency, per-model breakdown, recent request metadata
- `byom_routes` — active tier mappings (`flash`, `flash_lite`, `pro`), background guard, multimodal auto-route, fallback order

## 2. Non-Interactive CLI for Agents (`--json`)
When shell access is available, all common setup and diagnostics tasks run cleanly in one command:
- **Full diagnostics**: `agy-byom doctor --json`
- **Auto-detect & add local runtimes** (Ollama, LM Studio, vLLM, llama.cpp): `agy-byom detect-local --add --sync --json`
- **Add any cloud provider** (using env var for secret safety):
  `agy-byom add-provider --preset openrouter --api-key-env OPENROUTER_API_KEY --model anthropic/claude-sonnet-4.5 --sync --json`
  Supported presets: `anthropic`, `openai`, `openai-responses`, `openrouter`, `deepseek`, `groq`, `together`, `fireworks`, `gemini`, `meta`, `qwen`, `zai`, `kimi`, `ollama`, `lmstudio`, `chatgpt`
- **Verify tool-calling compatibility**: `agy-byom test-tools --provider <id> --model <modelId> --json`
- **ChatGPT Subscription OAuth**: `agy-byom chatgpt status --json` / `agy-byom chatgpt models --add --sync --json`
- **Sync Antigravity (App 2.0 / IDE / CLI)**: `agy-byom sync-antigravity`

## 3. UI Control Planes
- **BYOM Studio Sidecar** inside Antigravity (App 2.0 / IDE, right pane) — the single UI
