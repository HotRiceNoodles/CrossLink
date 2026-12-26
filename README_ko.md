<div align="center">

<img src="imgs/crosslink.svg" alt="CrossLink" width="100%">

[English](README.md) · [中文](README_zh.md) · [한국어](README_ko.md) · [العربية](README_ar.md)

[![CI](https://github.com/HotRiceNoodles/CrossLink/actions/workflows/ci.yml/badge.svg)](https://github.com/HotRiceNoodles/CrossLink/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/HotRiceNoodles/CrossLink)](https://github.com/HotRiceNoodles/CrossLink/releases)
[![Go](https://img.shields.io/badge/Go-1.26.2%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue)](LICENSE)

# CrossLink · 자체 호스팅 AI 게이트웨이

기존 OpenAI 또는 Anthropic SDK로 여러 공급자의 모델을 호출하세요. CrossLink가 프로토콜을 변환하고 장애 시 공급자를 전환합니다. 하나의 대시보드에서 API 키, 사용량, MCP 도구 권한을 관리할 수 있습니다.

**[빠른 시작](#빠른-시작) · [로컬 데모](#로컬-데모) · [실제 모델 연결](#실제-모델-연결) · [SDK 마이그레이션](#sdk-마이그레이션) · [에이전트 클라이언트](#에이전트-클라이언트-호환성) · [문서](docs/README.md)**

</div>

<table align="center">
  <tr>
    <td align="center"><sub>프로젝트 후원사</sub><br><a href="https://geekhoner.com/"><strong>GEEKHONER</strong></a></td>
    <td>하나의 OpenAI 호환 API로 GPT, Claude, Gemini, DeepSeek를 이용하세요.</td>
  </tr>
</table>

## 왜 CrossLink인가

| 목표 | 작동 방식 |
|---|---|
| Anthropic SDK로 DeepSeek 호출 | 스트리밍과 도구 호출을 포함해 OpenAI Chat Completions와 Anthropic Messages를 양방향으로 변환합니다. |
| 요청 제한 시 서비스 유지 | 모델 하나에 여러 공급자를 연결합니다. 요청 제한과 할당량 소진에 서로 다른 대기 시간을 적용하고 전환 내역을 응답 헤더에 표시합니다. |
| 팀별 도구 접근 관리 | 키, 팀, 역할별로 MCP 도구를 허용하거나 차단하고 호출을 기록합니다. |
| 프롬프트에 포함된 인증 정보 감지 | 모델별 가드레일로 민감한 정보를 차단하거나 마스킹하고 탐지 내역을 기록할 수 있습니다. |
| 비용과 지연 시간 파악 | 대시보드에서 요청 수, 토큰 사용량, 비용, 첫 토큰 지연 시간과 오류율을 확인합니다. |

OpenAI, Anthropic, Azure OpenAI, DeepSeek, Qwen, Ollama 및 기타 OpenAI 호환 서비스를 연결할 수 있습니다.

<p align="center">
  <img src="imgs/Dashboard.png" alt="사용량, 비용 및 지연 시간 대시보드" width="840">
</p>

## 빠른 시작

Linux 터미널에 Git, Bash, curl, Docker Engine 23+ 및 Docker Compose v2를 준비하세요. `docker info`가 정상 동작하고 **80번 포트가 비어 있는지** 확인하세요. Compose가 PostgreSQL과 Redis도 실행합니다.

```bash
git clone https://github.com/HotRiceNoodles/CrossLink.git
cd CrossLink
bash scripts/install.sh
curl -fsS http://localhost/health
```

기본값인 `docker`를 선택하고 비밀번호를 설정하세요. `{"status":"ok"}`가 나오면 준비가 끝난 것입니다. [대시보드](http://localhost)에 `admin`과 저장소 루트의 `.env`에 있는 `ADMIN_PASSWORD`로 처음 로그인하고 비밀번호를 변경하세요.

> `.env`를 안전하게 백업하세요. `ENCRYPTION_KEY`는 분실하면 복구할 수 없습니다. 호스트의 80번 포트에 HTTP가 열리므로 신뢰할 수 있는 환경에서 테스트하고 외부 공개 전에 [HTTPS](docs/deployment.md#reverse-proxy)를 설정하세요.

**아래 두 방법 중 하나**를 선택한 뒤 [첫 요청](#첫-요청-보내기)을 보내세요. 저장소 루트에서 같은 Bash 세션을 사용하세요.

### 로컬 데모

공급자 키 없이 체험할 수 있습니다. 새 설치에서 한 번만 실행하세요. OpenSSL로 생성한 데모 키는 `mock-gpt4`와 `mock-sonnet`만 허용합니다. 유료 모델 호출 없이 게이트웨이를 거칩니다.

```bash
export CROSSLINK_MODEL=mock-gpt4
demo_token=$(openssl rand -hex 24) &&
export CROSSLINK_API_KEY="cl-demo-$demo_token" &&
printf '\nDEMO_ENABLED=true\nDEMO_API_KEY=%s\n' "$CROSSLINK_API_KEY" >> .env &&
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d --wait
```

`.env`에 이미 설정이 있으면 중복 추가하지 말고 기존 값을 사용하세요. 준비가 끝나면 [요청을 보내거나](#첫-요청-보내기) [데모 페이지](http://localhost/demo)를 여세요.

### 실제 모델 연결

1. [대시보드](http://localhost)에서 **Providers**를 여세요.
2. 공급자를 추가하거나 편집하세요. DeepSeek의 경우 `OpenAI Compatible`을 선택하고 `https://api.deepseek.com/v1`과 공급자 키를 입력한 뒤 활성화하세요.
3. 모델을 추가하세요. **Model Name**에 앱에서 쓸 `team-chat`을, **Provider Model**에 계정에서 사용 가능한 모델 ID(예: `deepseek-chat`)를 입력하고 저장한 뒤 활성화하세요.
4. **API Keys**에서 게이트웨이 키를 생성하고 복사하세요. 권한을 제한한다면 `team-chat`과 OpenAI를 허용하세요. 두 SDK를 모두 테스트하려면 Anthropic도 허용하세요.

<details>
<summary>모델 매핑 화면 보기</summary>

![모델 매핑 화면 보기](imgs/Provider.png)

</details>

아래 프롬프트에 **게이트웨이 키**를 붙여 넣으세요. 입력은 표시되지 않습니다. 공급자 키는 대시보드에만 입력하세요. 실제 요청에는 비용이 발생할 수 있습니다.

```bash
export CROSSLINK_MODEL=team-chat
export CROSSLINK_API_KEY
read -rs -p 'CrossLink API key: ' CROSSLINK_API_KEY && echo
```

### 첫 요청 보내기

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

`choices[0].message.content`에서 응답을 확인하세요. 데모의 기본 응답은 다음과 같습니다.

```text
[Mock] Model: mock-gpt4. Received 1 messages. This is a simulated response.
```

<details>
<summary>첫 요청 문제 해결</summary>

- **연결 실패** — 80번 포트 충돌과 아래 서비스 상태 및 로그를 확인한 뒤 `/health`를 다시 호출하세요.
- **401 또는 403** — 현재 터미널의 게이트웨이 키와 모델 및 프로토콜 권한을 확인하세요.
- **모델 또는 공급자 오류** — `CROSSLINK_MODEL`이 공개 모델명과 일치하는지 확인하고 공급자의 모델 ID, 키, 할당량을 점검하세요.
- **로그인 실패** — `ADMIN_PASSWORD`는 초기 암호입니다. 변경 후에는 데이터베이스의 값이 적용되므로 `.env`를 수정해도 초기화되지 않습니다.
- **큰 요청에서 413** — 모델 API(`/v1/`)는 요청당 최대 10 MB, 그 외 엔드포인트는 50 MB까지 허용합니다. 대시보드에 전혀 기록이 없는 413은 게이트웨이 앞의 리버스 프록시가 거절한 것입니다. 해당 프록시의 `client_max_body_size`를 게이트웨이 한도 이상으로 설정하세요(nginx 기본값은 1 MB).

```bash
docker compose --env-file .env -f deployments/docker-compose.prod.yaml ps
docker compose --env-file .env -f deployments/docker-compose.prod.yaml logs --tail=80 gateway
```

</details>

## SDK 마이그레이션

두 예제 모두 앞서 설정한 환경 변수를 사용합니다. DeepSeek에 연결한 `team-chat`을 두 SDK에서 호출해 프로토콜 변환을 확인하세요.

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

기존 앱을 이전할 때는 먼저 기존 모델명을 매핑하세요. 대시보드에서 한 번에 최대 100개의 기존 키를 가져와 모델과 프로토콜을 제한할 수 있습니다. 한 클라이언트의 `base_url`을 바꾸고 요청을 검증한 후 나머지를 이전하세요.

## 에이전트 클라이언트 호환성

**클라이언트 13종 모두 호환성 테스트를 통과했습니다.**

표의 ‘세 프로토콜 모두’는 OpenAI Chat Completions, OpenAI Responses, Anthropic Messages를 뜻합니다.

| 번호 | 클라이언트 | 유형 | 프로토콜 | 결과 |
|---:|---|---|---|:---:|
| 1 | Codex | 개발 도구 | OpenAI 프로토콜 | 통과 |
| 2 | Claude Code | 터미널 CLI | Anthropic | 통과 |
| 3 | OpenClaw | 개인 AI 비서 | 세 프로토콜 모두 | 통과 |
| 4 | OpenCode | 터미널 CLI | 세 프로토콜 모두 | 통과 |
| 5 | AnythingLLM | RAG 클라이언트 | OpenAI 호환 | 통과 |
| 6 | ZCode | 클라이언트 | 세 프로토콜 모두 | 통과 |
| 7 | WorkBuddy | 클라이언트 | OpenAI 호환 | 통과 |
| 8 | Trae | AI IDE | 세 프로토콜 모두 | 통과 |
| 9 | OpenDesign | 클라이언트 | OpenAI + Anthropic | 통과 |
| 10 | AutoClaw | 클라이언트 | 세 프로토콜 모두 | 통과 |
| 11 | Cherry Studio | 범용 AI GUI | 세 프로토콜 모두 | 통과 |
| 12 | Dify | AI 앱 오케스트레이션 플랫폼 | OpenAI 호환 | 통과 |
| 13 | n8n | 워크플로 오케스트레이션 플랫폼 | 세 프로토콜 모두 | 통과 |

## 더 알아보기

- [라우팅 및 장애 조치](docs/routing-and-failover.md) · 가중치, 순환, 지연 시간, 비용 기반 전략과 `x-crosslink-fallback-*` 헤더
- [모델 매핑](docs/model-mapping.md) · 앱의 모델명을 유지하면서 공급자 변경
- [MCP 게이트웨이](docs/mcp-gateway.md) · 서버 등록, 도구 검색, 권한 및 감사
- [API 참조](docs/api-reference.md) · 요청 형식, 오류 및 [로컬 OpenAPI 명세](http://localhost/openapi.json).
- [배포](docs/deployment.md) · 수동 설치, 미러, 소스 빌드(Go 1.26.2+), GM 암호화 및 확장. [아키텍처](docs/architecture.md)와 [변경 내역](CHANGELOG.md)도 참고하세요.

<details>
<summary>MCP 대시보드와 아키텍처 보기</summary>

![MCP](imgs/MCP.png)

![CrossLink](imgs/Architecture.png)

</details>

## 성능

2 vCPU, 1.6 GB 서버에서 Nginx 조정 후 **동시 스트리밍 사용자 3,000명에서 성공률 100%**, 5,000명에서 97.9%를 기록했습니다. 동시 사용자 수와 초당 요청 수는 다른 지표입니다.

<details>
<summary>두 설정과 최대 리소스 사용량 보기</summary>

실제 배포에서 측정(2026-12; 2 vCPU / 1.6GB 클라우드 머신에서 Docker Compose
전체 스택 실행 — 게이트웨이, nginx, PostgreSQL, Redis):

**기준 설정** (nginx `worker_connections=1024`):

| 동시 스트리밍 사용자 | 성공률 | 게이트웨이 피크 |
|---|---|---|
| 500 | 100% | — |
| 800 | 100% | 코어 1개의 65% / 140MiB |
| 1000 | 98.7% | 한계: nginx 연결 수 |

**nginx 튜닝 후** (`worker_connections=16384` + `backlog=8192`, 게이트웨이 제한 20000):

| 동시 스트리밍 사용자 | 성공률 | 게이트웨이 피크 |
|---|---|---|
| 2000 | 100% | — |
| 3000 | 100% | 코어 1개의 95% / 306MiB |
| 5000 | 97.9% | 한계: 게이트웨이 인증 계층 (Redis/DB 조회) |

</details>

## 업그레이드

업데이트 전 상태를 확인하세요. 체크아웃이 업스트림보다 뒤처져 있으면 스크립트가 먼저
fast-forward로 코드를 가져옵니다(직접 `git pull`할 필요 없음). fast-forward만 수행하며
로컬 수정 사항이나 커밋이 있으면 진행하지 않고 중단합니다.

| 명령 | 용도 |
|---|---|
| `bash scripts/upgrade.sh --check` | 업데이트 확인 |
| `bash scripts/upgrade.sh --status` | 설치 상태 확인 |
| `bash scripts/upgrade.sh` | 전체 업그레이드 |
| `bash scripts/upgrade.sh --frontend` | 프런트엔드만 |
| `bash scripts/upgrade.sh --backend` | 백엔드만 |
| `bash scripts/upgrade.sh --rollback` | 이전 버전 복원 |
| `bash scripts/upgrade.sh --recover-env` | 손상된 `.env` 복구 |

<details>
<summary>백업과 롤백</summary>

백엔드 변경 전에 데이터베이스를 백업하고 시작에 실패하면 이전 이미지를 복원합니다. 이전 버전으로 돌아가려면 `bash scripts/upgrade.sh --rollback`을 사용하세요. [배포 문서](docs/deployment.md#upgrading-an-existing-install)를 참고하세요.

</details>

## 로드맵

- [ ] 프로바이더 가드 얼럿 규칙 (Enterprise) — 진행 중
- [ ] 가드레일 엔진 생태계 확장 (ML 기반 분류기)
- [ ] 멀티 팀 예산과 감사 (Enterprise)
- [ ] 인스턴스 간 설정 번들 내보내기/가져오기 (CLI) — CrossLink 인스턴스 사이에
  프로바이더/모델/규칙 집합 전체 마이그레이션

요청 사항이 있나요? [Discussion](https://github.com/HotRiceNoodles/CrossLink/discussions)을
열거나 [기능 요청](https://github.com/HotRiceNoodles/CrossLink/issues/new/choose)을
제출하세요.

---

## 커뮤니티 및 지원

- 💬 **질문과 아이디어** — [GitHub Discussions](https://github.com/HotRiceNoodles/CrossLink/discussions)
- 🐛 **버그 리포트** — [issue 열기](https://github.com/HotRiceNoodles/CrossLink/issues/new/choose) (bug-report 템플릿 사용)
- 🔒 **보안 리포트** — 비공개 공개 절차는 [SECURITY.md](SECURITY.md) 참고
- **행동 강령** — [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) 참고
- ⭐ **프로젝트가 마음에 드나요?** 스타를 주세요 — 다른 사람들이 CrossLink를
  찾는 데 도움이 됩니다.

---

## 기여하기

어떤 크기의 기여든 환영합니다 — 버그 수정, 기능, 문서, 아이디어 모두 좋습니다.

1. 저장소를 Fork
2. 기능 브랜치 생성 (`git checkout -b feature/my-feature`)
3. 변경 사항 커밋 (`git commit -m 'Add some feature'`)
4. 브랜치 푸시 (`git push origin feature/my-feature`)
5. Pull Request 열기

자세한 지침은 [CONTRIBUTING.md](CONTRIBUTING.md)를 참고하세요.

### 개발

```bash
make build          # 바이너리 빌드 (bin/crosslink)
make run            # 서버 실행
make test           # 전체 테스트 실행
make lint           # golangci-lint 실행
make clean          # 빌드 산출물 정리
```

## 기여자

CrossLink에 기여한 모든 분들께 감사드립니다!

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

## 스폰서

CrossLink를 후원해 주신 **[GEEKHONER](https://geekhoner.com/)**에 감사드립니다.

CrossLink는 독립적인 자원봉사 기반 오픈소스 프로젝트입니다. 스폰서는 CI 러너
시간, 공개 데모 인스턴스, 문서 번역, 보안 리뷰 비용에 쓰입니다.

<p align="center">
  <a href="https://github.com/sponsors/HotRiceNoodles">
    <img src="https://img.shields.io/badge/Sponsor-%E2%9D%A4-ea4aaa?style=for-the-badge&logo=githubsponsors" alt="Sponsor on GitHub">
  </a>
</p>

**프로덕션에서 CrossLink를 사용하고 계신가요?** 여러분의 회사 로고가 이곳에,
메인테이너 우선 지원과 함께 표시될 수 있습니다.
[Discussions](https://github.com/HotRiceNoodles/CrossLink/discussions)로 연락하거나
직접 스폰서 되세요 — 모든 스폰서가 이 섹션에 표시됩니다.

---

## 스타 히스토리

<p align="center">
  <a href="https://star-history.com/#HotRiceNoodles/CrossLink&Date">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=HotRiceNoodles/CrossLink&type=Date&color=orange" />
      <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=HotRiceNoodles/CrossLink&type=Date&color=orange" width="720" />
    </picture>
  </a>
</p>

---

## 보안

보안 정책과 취약점 리포트 지침은 [SECURITY.md](SECURITY.md)를 참고하세요.

---

## 라이선스

[Apache License 2.0](LICENSE)
