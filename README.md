# Gemini API CLI (`gemini-api`)

[![Release](https://img.shields.io/github/v/release/google-gemini/gemini-api-cli)](https://github.com/google-gemini/gemini-api-cli/releases)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](https://opensource.org/licenses/Apache-2.0)

**Gemini models and managed agents for the agent you already use.**

A single, stateless binary that brings the Gemini API to coding agents, shell scripts, and CI pipelines. Give Antigravity, Claude Code, Codex, Cursor, or any agent with shell access a way to generate media, analyze files, and run background agents without adding SDK code to your project.

[Documentation](https://aistudio.google.com/docs/cli) · [Install](#installation) · [Quick start](#quick-start) · [Get an API key](https://aistudio.google.com/api-keys) · [Releases](https://github.com/google-gemini/gemini-api-cli/releases)

```bash
gemini-api image "A friendly robot mascot for a developer tool" --out ./assets/
```

A prompt goes in, an image lands in your project, and your agent gets the file path back to keep building.

> [!NOTE]
> `gemini-api` is a stateless API client, not an interactive coding agent. It is separate from `@google/gemini-cli`, which is deprecated. Building Gemini into application code? Use the [Google GenAI SDKs](https://aistudio.google.com/docs/libraries).

## What you can do

| Capability | Commands | What it does |
| :--- | :--- | :--- |
| [Text and reasoning](https://aistudio.google.com/docs/cli#generate) | `generate` | Stream text, pipe input from `stdin`, and continue multi-turn runs. |
| [Images](https://aistudio.google.com/docs/cli#image) | `image` | Generate, edit, mask, and upscale images straight to disk. |
| [Video and music](https://aistudio.google.com/docs/cli#music-video) | `video`, `music` | Create and edit video clips, or compose original music tracks. |
| [Speech and voices](https://aistudio.google.com/docs/cli#tts) | `tts`, `voices` | Synthesize single- or two-speaker speech and manage custom voices. |
| [Analysis and transcription](https://aistudio.google.com/docs/cli#analyze) | `analyze`, `transcribe` | Query PDFs, media, and public YouTube URLs; transcribe audio and video. |
| [Structured decisions](https://aistudio.google.com/docs/cli#decide) | `decide` | Evaluate yes/no, pick-one, and rating questions with calibrated probabilities. |
| [Managed agents](https://aistudio.google.com/docs/cli#managed-agents) | `agent` | Run Deep Research or sandboxed agents, plus custom agents and templates. |
| [Files and resources](https://aistudio.google.com/docs/cli#commands) | `files`, `models`, `environments`, `credentials`, `webhooks`, `triggers` | Upload reusable files, inspect models, and work with agent infrastructure. |

Each task command picks a default model automatically. Pass `-m` to choose another, or see the [command reference](https://aistudio.google.com/docs/cli#commands) for current defaults and subcommands. Some agent and sandbox management commands are experimental.

## Built for agents, scripts, and CI

- **Files on disk, paths on `stdout`:** Media and transcription commands write files locally and print only their paths, keeping raw base64 out of agent context.
- **Self-describing binary:** Inspect commands, flags, and request schemas offline with `--help`, `--usage`, and `--schema`. Pass full JSON payloads with `--body` when short flags are not enough.
- **Safe previews and clean output:** Validate API requests offline with `--dry-run` (credentials redacted, no network call). Emit JSON or compact [TOON](https://github.com/toon-format/spec), filter inline with `--jq`, and branch on typed [exit codes](https://aistudio.google.com/docs/cli#exit-codes).
- **Stateless and headless:** One zero-dependency Go binary for macOS, Linux, and Windows (`amd64` and `arm64`). Calls store no local conversation state; pass `--agent-mode` or `--no-interactive` for unattended runs.

## Installation

**macOS and Linux**

```bash
curl -fsSL https://raw.githubusercontent.com/google-gemini/gemini-api-cli/main/scripts/install.sh | bash
```

**Windows (PowerShell)**

```powershell
iwr -useb https://raw.githubusercontent.com/google-gemini/gemini-api-cli/main/scripts/install.ps1 | iex
```

**Go**

```bash
go install github.com/google-gemini/gemini-api-cli/cmd/gemini-api@latest
```

For version pinning and Go version requirements, see the [installation guide](https://aistudio.google.com/docs/cli#install). For manual downloads, get prebuilt binaries from [GitHub Releases](https://github.com/google-gemini/gemini-api-cli/releases).

## Quick start

### 1. Set your API key

Get a key from [Google AI Studio](https://aistudio.google.com/api-keys) with guided setup, or set an environment variable:

```bash
# Interactive setup (saves to your OS keychain, or config file if unavailable)
gemini-api auth login

# Or export a key for shells, agent subprocesses, and CI
export GEMINI_API_KEY="YOUR_API_KEY"
```

Default models for text, analysis, image, video, and music require a paid API key ([manage billing](https://aistudio.google.com/spend)). See the [workflows guide](https://aistudio.google.com/docs/cli#workflows) for Free-tier options, and [authentication](https://aistudio.google.com/docs/cli#authentication) for credential precedence and OAuth.

### 2. Try a few commands

```bash
# Generate text
gemini-api generate "Explain consistent hashing in three sentences."

# Synthesize a voiceover
gemini-api tts "Welcome. Let's build something together." --out ./assets/welcome.wav

# Run a yes/no check with calibrated probabilities
echo "The mug arrived cracked." | gemini-api decide --stdin "Is the item damaged?"
```

Work with local files the same way:

<!-- readme-examples: skip (needs local files) -->
```bash
gemini-api analyze -i report.pdf "Summarize the key findings in three bullets."
gemini-api transcribe -i interview.mp4 --format srt --out interview.srt
```

For media commands, pointing `--out` at a directory (or omitting it) names the file automatically from the returned MIME type. Run `gemini-api --help` for all commands, or add `--dry-run` to preview an API request offline.

### 3. Add the skill to your coding agent

Install the bundled [`gemini-api-cli` skill](https://github.com/google-gemini/gemini-skills/tree/main/skills/gemini-api-cli) so your agent knows when and how to call `gemini-api`:

```bash
gemini-api install-skill
```

Pass `--agent <name>` (for example, `antigravity`, `claude-code`, `codex`, or `cursor`) to skip the prompt in scripts, and add `--global` to install across projects. For the latest skill via `npx`, the Antigravity plugin, and a manual `AGENTS.md` snippet, see the [agent setup guide](https://aistudio.google.com/docs/cli#agent-instructions).

## Documentation

Full, up-to-date documentation lives on [Google AI Studio](https://aistudio.google.com/docs/cli).

| Topic | Links |
| :--- | :--- |
| **CLI guide** | [Overview](https://aistudio.google.com/docs/cli), [how it works](https://aistudio.google.com/docs/cli#how-it-works), [choosing a tool](https://aistudio.google.com/docs/cli#choose-tool) |
| **Setup and auth** | [Installation](https://aistudio.google.com/docs/cli#install), [authentication](https://aistudio.google.com/docs/cli#authentication), [API keys](https://aistudio.google.com/docs/api-key), [agent setup](https://aistudio.google.com/docs/cli#agent-instructions) |
| **Reference** | [Commands and defaults](https://aistudio.google.com/docs/cli#commands), [custom `--body` requests](https://aistudio.google.com/docs/cli#custom-bodies), [exit codes](https://aistudio.google.com/docs/cli#exit-codes), [limitations](https://aistudio.google.com/docs/cli#limitations) |
| **Modality guides** | [Images](https://aistudio.google.com/docs/image-generation), [video](https://aistudio.google.com/docs/omni), [music](https://aistudio.google.com/docs/music-generation), [speech](https://aistudio.google.com/docs/speech-generation), [transcription](https://aistudio.google.com/docs/transcribe) |
| **API and platform** | [Interactions API](https://aistudio.google.com/docs/interactions-overview), [Decisions API](https://aistudio.google.com/docs/decisions-api), [managed agents](https://aistudio.google.com/docs/agents), [models](https://aistudio.google.com/docs/models), [pricing](https://aistudio.google.com/docs/pricing) |
| **Self-hosted environments** | [In-repo deployment recipes](docs/self-hosted/README.md), [self-hosted guide](https://aistudio.google.com/docs/agent-environment#self-hosted-environments) |
| **Coding agents and skills** | [Coding agent setup](https://aistudio.google.com/docs/coding-agents), [published skill](https://github.com/google-gemini/gemini-skills/tree/main/skills/gemini-api-cli), [bundled `SKILL.md`](internal/cli/custom/skill/SKILL.md) |
| **Releases and history** | [GitHub Releases](https://github.com/google-gemini/gemini-api-cli/releases), [CHANGELOG.md](CHANGELOG.md) |

## Status and feedback

The `gemini-api` CLI is in **beta**. It is built on the [Interactions API](https://aistudio.google.com/docs/interactions-overview), which is Generally Available. Breaking changes may occur between CLI releases, so pin a specific [release version](https://github.com/google-gemini/gemini-api-cli/releases) in CI and automated workflows.

- **Bugs and feedback:** Open an issue in [GitHub Issues](https://github.com/google-gemini/gemini-api-cli/issues).
- **Contributions:** We do not accept external pull requests; opened PRs are closed without review. See [CONTRIBUTING.md](CONTRIBUTING.md).
- **Security:** See the [security policy](https://github.com/google-gemini/gemini-api-cli/security/policy) to report a vulnerability.

## License

Copyright 2026 Google LLC

All software is licensed under the Apache License, Version 2.0 (Apache 2.0); you may not use this file except in compliance with the Apache 2.0 license. You may obtain a copy of the Apache 2.0 license at: https://www.apache.org/licenses/LICENSE-2.0

All other materials are licensed under the Creative Commons Attribution 4.0 International License (CC BY 4.0). You may obtain a copy of the CC-BY license at: https://creativecommons.org/licenses/by/4.0/legalcode.
