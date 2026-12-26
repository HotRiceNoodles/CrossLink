<div align="center">

<img src="imgs/crosslink.svg" alt="CrossLink" width="100%">

[English](README.md) · [中文](README_zh.md) · [한국어](README_ko.md) · [العربية](README_ar.md)

[![CI](https://github.com/HotRiceNoodles/CrossLink/actions/workflows/ci.yml/badge.svg)](https://github.com/HotRiceNoodles/CrossLink/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/HotRiceNoodles/CrossLink)](https://github.com/HotRiceNoodles/CrossLink/releases)
[![Go](https://img.shields.io/badge/Go-1.26.2%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue)](LICENSE)

# CrossLink · Self-hosted AI gateway

Keep your OpenAI or Anthropic SDK when you switch providers. CrossLink translates requests and handles failover. Manage API keys, usage and MCP tool permissions from one dashboard.

**[Quick start](#quick-start) · [Local demo](#local-demo) · [Connect a provider](#connect-a-provider) · [Migrate an SDK](#migrate-an-sdk) · [Agent clients](#agent-client-compatibility) · [Docs](docs/README.md)**

</div>

<table align="center">
  <tr>
    <td align="center"><sub>Sponsored by</sub><br><a href="https://geekhoner.com/"><strong>GEEKHONER</strong></a></td>
    <td>Access GPT, Claude, Gemini and DeepSeek through one OpenAI-compatible API.</td>
  </tr>
</table>

## Why CrossLink

| What you need | How CrossLink handles it |
|---|---|
| Call DeepSeek from the Anthropic SDK | Translate between OpenAI Chat Completions and Anthropic Messages in both directions, including streams and tool calls. |
| Keep serving requests during a rate limit | Map several providers to one model. Rate limits and exhausted quotas trigger different cooldowns. Response headers show when the gateway switched providers. |
| Give teams different sets of tools | Allow or deny individual MCP tools by key, team or role and audit calls. |
| Catch credentials in prompts | Configure guardrails per model to block, mask or log matches. |
| Track spend and latency | Inspect request volume, token usage, cost, time to first token and error rate in the dashboard. |

Connect OpenAI, Anthropic, Azure OpenAI, DeepSeek, Qwen, Ollama and other OpenAI-compatible services.

<p align="center">
  <img src="imgs/Dashboard.png" alt="CrossLink dashboard with usage, cost and latency metrics" width="840">
</p>

## Quick start

Use a local Linux terminal with Git, Bash, curl, Docker Engine 23+ and Docker Compose v2. Check that `docker info` works and **port 80 is free**. Compose runs PostgreSQL and Redis for you.

```bash
git clone https://github.com/HotRiceNoodles/CrossLink.git
cd CrossLink
bash scripts/install.sh
curl -fsS http://localhost/health
```

Accept the default `docker` deployment and set database and Redis passwords. Leave the admin password blank to generate one. Expect `{"status":"ok"}` from the health check. Sign in to the [dashboard](http://localhost) as `admin` with `ADMIN_PASSWORD` from the repository’s `.env` and change the password when prompted.

> Back up `.env` securely. A lost `ENCRYPTION_KEY` cannot be recovered. The stack publishes HTTP on host port 80. Use a trusted environment and [configure HTTPS](docs/deployment.md#reverse-proxy) before opening access.

**Choose one path below**, then [send your first request](#send-your-first-request). Run all commands in the same Bash session from the repository root.

### Local demo

No provider account required. Run this once on a fresh install. OpenSSL generates a demo key restricted to `mock-gpt4` and `mock-sonnet`. Requests go through the gateway without calling a paid upstream.

```bash
export CROSSLINK_MODEL=mock-gpt4
demo_token=$(openssl rand -hex 24) &&
export CROSSLINK_API_KEY="cl-demo-$demo_token" &&
printf '\nDEMO_ENABLED=true\nDEMO_API_KEY=%s\n' "$CROSSLINK_API_KEY" >> .env &&
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d --wait
```

If these settings already exist in `.env`, reuse them instead of appending duplicates. Once ready, [send a request](#send-your-first-request) or open the [demo page](http://localhost/demo).

### Connect a provider

1. In the [dashboard](http://localhost), open **Providers**.
2. Add or edit a provider. For DeepSeek, choose `OpenAI Compatible`, enter `https://api.deepseek.com/v1` and the key issued by DeepSeek, then enable the provider.
3. Add a model under that provider. Set **Model Name** to `team-chat`, the name your app will use. Set **Provider Model** to a model ID available to your account, such as `deepseek-chat`. Save and enable the model.
4. Under **API Keys**, create and copy a gateway key. If you restrict access, allow `team-chat` and OpenAI. Allow Anthropic too if you plan to try both SDKs.

<details>
<summary>View the model mapping form</summary>

![View the model mapping form](imgs/Provider.png)

</details>

Paste your **gateway key** at the prompt. Input stays hidden. Keep the provider key in the dashboard. Live requests may incur charges.

```bash
export CROSSLINK_MODEL=team-chat
export CROSSLINK_API_KEY
read -rs -p 'CrossLink API key: ' CROSSLINK_API_KEY && echo
```

### Send your first request

```bash
curl -sS http://localhost/v1/chat/completions \
  -H "Authorization: Bearer $CROSSLINK_API_KEY" \
  -H 'Content-Type: application/json' \
  --data-binary @- <<JSON
{
  "model": "$CROSSLINK_MODEL",
  "messages": [{"role": "user", "content": "Hello!"}]
}
JSON
```

Look for a reply in `choices[0].message.content`. The default demo returns this text.

```text
[Mock] Model: mock-gpt4. Received 1 messages. This is a simulated response.
```

<details>
<summary>Troubleshoot the first request</summary>

- **Connection failed** — check for a port 80 conflict, inspect the services and logs below, then retry `/health`.
- **401 or 403** — check the gateway key in this terminal and its model and protocol permissions.
- **Model unavailable or upstream error** — match `CROSSLINK_MODEL` to the public model name, then check the upstream ID, credentials and quota.
- **Login failed** — `ADMIN_PASSWORD` seeds the first login only. After a password change the database is authoritative. Editing `.env` will not reset it.
- **413 on a large request** — the model API accepts up to 10 MB per request (`/v1/`), other endpoints 50 MB. A 413 that never shows up in the dashboard was rejected before the gateway, by a reverse proxy in front of it: its `client_max_body_size` must be at least the gateway's limit (nginx defaults to 1 MB).

```bash
docker compose --env-file .env -f deployments/docker-compose.prod.yaml ps
docker compose --env-file .env -f deployments/docker-compose.prod.yaml logs --tail=80 gateway
```

</details>

## Migrate an SDK

Both examples reuse the environment variables above. Try calling the same DeepSeek-backed `team-chat` model from each SDK to see protocol translation in action.

| API | `base_url` | HTTP |
|---|---|---|
| OpenAI Chat Completions | `http://localhost/v1` | `POST /v1/chat/completions` |
| OpenAI Responses | `http://localhost/v1` | `POST /v1/responses` |
| Anthropic Messages | `http://localhost` | `POST /v1/messages` |

<details>
<summary>OpenAI · Python</summary>

```bash
python -m pip install openai
```

```python
import os
from openai import OpenAI

client = OpenAI(base_url="http://localhost/v1", api_key=os.environ["CROSSLINK_API_KEY"])
response = client.chat.completions.create(
    model=os.environ["CROSSLINK_MODEL"],
    messages=[{"role": "user", "content": "Hello!"}],
)
print(response.choices[0].message.content)
```

</details>

<details>
<summary>Anthropic · Python</summary>

```bash
python -m pip install anthropic
```

```python
import os
from anthropic import Anthropic

client = Anthropic(base_url="http://localhost", api_key=os.environ["CROSSLINK_API_KEY"])
response = client.messages.create(
    model=os.environ["CROSSLINK_MODEL"],
    max_tokens=256,
    messages=[{"role": "user", "content": "Hello!"}],
)
print(response.content[0].text)
```

</details>

**Keeping existing clients?** Map their existing model names first. To preserve client keys, import up to 100 at a time in the dashboard and scope them by model and protocol. Switch `base_url` on one client, verify a request, then migrate the remaining traffic.

## Agent client compatibility

**All 13 clients passed the compatibility tests.**

“All three” covers OpenAI Chat Completions, OpenAI Responses and Anthropic Messages.

| No. | Client | Type | Protocols | Result |
|---:|---|---|---|:---:|
| 1 | Codex | Developer tool | OpenAI protocol | Passed |
| 2 | Claude Code | Terminal CLI | Anthropic | Passed |
| 3 | OpenClaw | Personal AI assistant | All three | Passed |
| 4 | OpenCode | Terminal CLI | All three | Passed |
| 5 | AnythingLLM | RAG client | OpenAI-compatible | Passed |
| 6 | ZCode | Client | All three | Passed |
| 7 | WorkBuddy | Client | OpenAI-compatible | Passed |
| 8 | Trae | AI IDE | All three | Passed |
| 9 | OpenDesign | Client | OpenAI + Anthropic | Passed |
| 10 | AutoClaw | Client | All three | Passed |
| 11 | Cherry Studio | General-purpose AI GUI | All three | Passed |
| 12 | Dify | AI app orchestration | OpenAI-compatible | Passed |
| 13 | n8n | Workflow automation | All three | Passed |

## Explore CrossLink

- [Routing and failover](docs/routing-and-failover.md) · Compare weighted, round-robin, latency and cost strategies. Trace provider switches with `x-crosslink-fallback-*` headers.
- [Model mapping](docs/model-mapping.md) · Change upstreams while keeping model names stable for your apps.
- [MCP gateway](docs/mcp-gateway.md) · Register servers, discover tools, assign permissions and audit calls.
- [API reference](docs/api-reference.md) · Inspect request formats, errors and the [local OpenAPI spec](http://localhost/openapi.json).
- [Deployment](docs/deployment.md) · Manual installation, mirrors, native builds (Go 1.26.2+), GM cryptography and scaling. See also [architecture](docs/architecture.md) and the [changelog](CHANGELOG.md).

<details>
<summary>View the MCP dashboard and gateway architecture</summary>

![MCP](imgs/MCP.png)

![CrossLink](imgs/Architecture.png)

</details>

## Performance

On a 2 vCPU, 1.6 GB host with tuned Nginx settings, the stack recorded **100% success at 3,000 concurrent streaming users** and 97.9% at 5,000. These counts measure concurrent users, not requests per second.

<details>
<summary>View both configurations and peak resource usage</summary>

Measured on a real deployment (2026-12; 2 vCPU / 1.6GB cloud box running the
full Docker Compose stack — gateway, nginx, PostgreSQL, Redis):

**Baseline** (nginx `worker_connections=1024`):

| Simultaneous streaming users | Success | Gateway peak |
|---|---|---|
| 500 | 100% | — |
| 800 | 100% | 65% of one core / 140MiB |
| 1000 | 98.7% | ceiling: nginx connection count |

**With nginx tuned** (`worker_connections=16384` + `backlog=8192`, gateway limit 20000):

| Simultaneous streaming users | Success | Gateway peak |
|---|---|---|
| 2000 | 100% | — |
| 3000 | 100% | 95% of one core / 306MiB |
| 5000 | 97.9% | ceiling: gateway auth layer (Redis/DB lookups) |

</details>

## Upgrading

One script updates an existing install. It backs up the configuration before a
backend change, switches the image, waits for health, and puts the previous
version back if the new one fails to start:

| Command | Action |
|---|---|
| `bash scripts/upgrade.sh --check` | is there a newer commit? (no changes) |
| `bash scripts/upgrade.sh --status` | what is installed, what is recorded |
| `bash scripts/upgrade.sh` | frontend + backend |
| `bash scripts/upgrade.sh --frontend` | dashboard only |
| `bash scripts/upgrade.sh --backend` | gateway only |
| `bash scripts/upgrade.sh --rollback` | back to the previous versions |
| `bash scripts/upgrade.sh --recover-env` | rebuild a damaged `.env` from the running containers |

<details>
<summary>Exit codes, backups and rollback</summary>

- **Check first:** `--check` compares the deployed commit with upstream's
  head in about a second and builds nothing. Exit codes: `0` up to date,
  `10` update available, `2` cannot tell. When there is nothing new, a plain
  upgrade returns immediately — no build, no restart.
- **It fetches the code itself.** A local build compiles what is on disk,
  so when the checkout is behind upstream the script fast-forwards it to
  the new commit first — no `git pull` by hand. Fast-forward only, and only
  on a clean checkout: if you have local modifications, commits of your own,
  or a detached HEAD, it stops (exit `3`) and leaves them to you. If the
  upgrade then fails and the previous image is restored, the code goes back
  too. Set `CROSSLINK_NO_FETCH=1` to keep the checkout untouched.
- **Nothing else changes.** An upgrade replaces images only — passwords,
  API keys, `.env` and the data volumes are left as they are.
- **`.env` is checked first.** It is the one file that cannot be regenerated
  (lose `ENCRYPTION_KEY` and stored provider secrets are undecipherable), so
  every command verifies it is complete and the key is well-formed, and
  refuses — changing nothing — if it is not. If it was damaged by a bad
  edit or an interrupted write, `--recover-env` rebuilds it from the running
  containers, which still hold the last good values; it never prints them.
- **Downtime:** the frontend is swapped with a brief connection blip. The
  backend is a single replica, so its restart is a short outage (in-flight
  streams are drained first). If it does not become healthy, the previous
  image is restored automatically and the failed start is saved to
  `backups/` so the cause can be read afterwards.
- **Backups** are written to `backups/` before a backend switch (newest five
  are kept), because a new version may run database migrations at startup.
  The dump holds every table's structure and the data of all configuration
  tables (users, providers, keys, rules), but not the data of high-volume
  tables such as `usage_logs` — so its time and size stay the same however
  much traffic the gateway has served. Restoring it recovers configuration;
  keep a scheduled full dump for history. `CROSSLINK_BACKUP_MODE=full` takes
  a complete dump instead, and `CROSSLINK_NO_BACKUP=1` skips the backup.
- **One install per host.** Two stacks would share the image tags and
  switch each other's images; the script detects this and refuses.

On China networks the images are built with the CN Dockerfiles by default
(Go/npm mirrors pre-configured); `CROSSLINK_CN=0` selects the standard ones.

Also included: production-ready Nginx config (TLS, security headers, SSE streaming)
at `deployments/nginx/`, a Caddyfile for automatic HTTPS, a systemd unit, and a
dedicated GM (SM2/SM3/SM4) deployment with GmSSL/Nginx + TLCP at `deployments/gm/`.

→ See [Deployment](docs/deployment.md) for all options and multi-instance scaling notes.

</details>

## Roadmap

- [ ] Provider guard alert rules (Enterprise) — in progress
- [ ] Expanded guardrail engine ecosystem (ML-based classifiers)
- [ ] Multi-team budgets and audit (Enterprise)
- [ ] Cross-instance config bundle export/import (CLI) — migrate a full
  provider/model/rule set between CrossLink instances

Have a request? Open a [Discussion](https://github.com/HotRiceNoodles/CrossLink/discussions) or a [feature request](https://github.com/HotRiceNoodles/CrossLink/issues/new/choose).

---

## Community & Support

- 💬 **Questions & ideas** — [GitHub Discussions](https://github.com/HotRiceNoodles/CrossLink/discussions)
- 🐛 **Bug reports** — [open an issue](https://github.com/HotRiceNoodles/CrossLink/issues/new/choose) (use the bug-report template)
- 🔒 **Security reports** — see [SECURITY.md](SECURITY.md) for private disclosure
- **Conduct** — see [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md)
- ⭐ **Like the project?** Give it a star — it helps others find CrossLink.

---

## Contributing

We welcome contributions of all sizes — bug fixes, features, docs, or ideas.

1. Fork the repository
2. Create a feature branch (`git checkout -b feature/my-feature`)
3. Commit your changes (`git commit -m 'Add some feature'`)
4. Push to the branch (`git push origin feature/my-feature`)
5. Open a Pull Request

See [CONTRIBUTING.md](CONTRIBUTING.md) for detailed guidelines.

### Development

```bash
make build          # Build binary (bin/crosslink)
make run            # Run the server
make test           # Run all tests
make lint           # Run golangci-lint
make clean          # Remove build artifacts
```

## Contributors

Thanks to everyone who has contributed to CrossLink!

<p align="center">
  <a href="https://github.com/HotRiceNoodles"><img src="https://github.com/HotRiceNoodles.png" width="80px" alt="HotRiceNoodles" style="border-radius:50%"/></a>
  &nbsp;&nbsp;
  <a href="https://github.com/jinghunsanzu"><img src="https://github.com/jinghunsanzu.png" width="80px" alt="jinghunsanzu" style="border-radius:50%"/></a>
  &nbsp;&nbsp;
  <a href="https://github.com/ahfkfdkhdkfka-afk"><img src="https://github.com/ahfkfdkhdkfka-afk.png" width="80px" alt="ahfkfdkhdkfka-afk" style="border-radius:50%"/></a>
  &nbsp;&nbsp;
  <a href="https://github.com/OldHunter0"><img src="https://github.com/OldHunter0.png" width="80px" alt="OldHunter0" style="border-radius:50%"/></a>
</p>

---

## Sponsors

Thank you to **[GEEKHONER](https://geekhoner.com/)** for sponsoring CrossLink.

CrossLink is an independent, volunteer-built open-source project. Sponsorships
fund CI runner time, a public demo instance, documentation translations, and
security reviews.

<p align="center">
  <a href="https://github.com/sponsors/HotRiceNoodles">
    <img src="https://img.shields.io/badge/Sponsor-%E2%9D%A4-ea4aaa?style=for-the-badge&logo=githubsponsors" alt="Sponsor on GitHub">
  </a>
</p>

**Using CrossLink in production?** Your company logo can appear here, alongside
priority access to the maintainers. Reach out via
[Discussions](https://github.com/HotRiceNoodles/CrossLink/discussions) or sponsor
directly — every sponsor is listed in this section.

---

## Star History

<p align="center">
  <a href="https://star-history.com/#HotRiceNoodles/CrossLink&Date">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=HotRiceNoodles/CrossLink&type=Date&color=orange" />
      <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=HotRiceNoodles/CrossLink&type=Date&color=orange" width="720" />
    </picture>
  </a>
</p>

---

## Security

See [SECURITY.md](SECURITY.md) for our security policy and vulnerability reporting instructions.

---

## License

[Apache License 2.0](LICENSE)
