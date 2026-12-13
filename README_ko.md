<div align="center">

<img src="imgs/CrossLinkBanner.png" alt="CrossLink Banner">

<br/>

<img src="https://img.shields.io/badge/Go-1.22+-00ADD8?style=for-the-badge&logo=go" alt="Go Version">
<img src="https://goreportcard.com/badge/github.com/HotRiceNoodles/CrossLink?style=for-the-badge" alt="Go Report Card">
<img src="https://img.shields.io/badge/License-Apache%202.0-blue?style=for-the-badge" alt="License">
<img src="https://img.shields.io/badge/PRs-Welcome-brightgreen?style=for-the-badge" alt="PRs Welcome">

<br/>

<img src="https://github.com/HotRiceNoodles/CrossLink/actions/workflows/ci.yml/badge.svg?style=for-the-badge" alt="CI">
<img src="https://img.shields.io/github/v/release/HotRiceNoodles/CrossLink?style=for-the-badge" alt="Latest Release">
<img src="https://img.shields.io/github/stars/HotRiceNoodles/CrossLink?style=for-the-badge" alt="Stars">
<img src="https://img.shields.io/github/discussions/HotRiceNoodles/CrossLink?style=for-the-badge" alt="Discussions">

<br/>
<br/>

# CrossLink

### 하나의 게이트웨이. 모든 모델. 벤더 종속 제로.

**OpenAI 및 Anthropic 호환 LLM API 게이트웨이**

[English](README.md) | [中文](README_zh.md) | [العربية](README_ar.md) | [한국어](README_ko.md)

양방향 프로토콜 변환, 오류 분류 기반 페일오버, 툴 단위 RBAC가 있는 MCP 게이트웨이,
플러그형 가드레일, 기본 내장 관리 대시보드를 갖춘 통합 프록시 — OpenAI, Anthropic,
Azure, DeepSeek, Qwen, Ollama 및 모든 OpenAI 호환 프로바이더를 지원합니다.

[빠른 시작](#빠른-시작) · [몇 분 만의 마이그레이션](#몇-분-만의-마이그레이션) · [왜 CrossLink인가?](#왜-crosslink인가) · [핵심 하이라이트](#핵심-하이라이트) · [성능](#성능) · [문서](docs/README.md) · [스폰서](#스폰서)

</div>

---

## 빠른 시작

### 스크립트 하나로 게이트웨이 전체 시작 (Docker Compose)

```bash
git clone https://github.com/HotRiceNoodles/CrossLink.git
cd CrossLink
bash scripts/install.sh
```

이 스크립트는 환경 점검, 이미지 빌드/풀, 최초 1회 초기화를 수행한 뒤 게이트웨이,
대시보드, PostgreSQL, Redis를 모두 시작합니다. 완료되면 모든 서비스가 단일 진입점
`http://localhost` (80 포트)에서 제공됩니다.

**사전 요구 사항:** Docker 및 Docker Compose (루트가 아닌 사용자: `sudo usermod -aG
docker $USER` 후 재로그인, 또는 명령 앞에 `sudo` 붙이기), **또는** 소스 빌드용
Go 1.22+. PostgreSQL 14+ (또는 KingbaseES)와 Redis 7+는 Compose 외부에서 실행할
때만 필요합니다.

> **데이터베이스 지원:** PostgreSQL 14+와 KingbaseES는 마이그레이션이 완전한
> 1급 백엔드입니다. MySQL과 SQLite는 **실험적**입니다 — 마이그레이션이 초기
> 스키마까지만 제공되며 평가용으로만 적합합니다.

> **프로바이더 키가 아직 없나요?** 무비용 데모 모드를 켜보세요 (mock 프로바이더 +
> 데모 키로 공개 `/demo` 페이지 구동) — [데모 모드](#demo-mode) 참고.

<p align="center">
  <img src="imgs/Dashboard.png" alt="관리 대시보드 개요" width="720">
</p>
<p align="center"><em>관리 대시보드: 요청량, 비용, 토큰 사용량, 지연시간, 오류율, 모델 분포를 한눈에.</em></p>

### 첫 요청 보내기

관리 대시보드(`http://localhost`)에서 API 키를 생성한 뒤:

```bash
curl http://localhost/v1/chat/completions \
  -H "Authorization: Bearer cl-your-api-key" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "deepseek-chat",
    "messages": [{"role": "user", "content": "Hello!"}]
  }'
```

**OpenAI SDK (Python)**

```python
from openai import OpenAI

client = OpenAI(
    base_url="http://localhost/v1",
    api_key="cl-your-api-key"
)

response = client.chat.completions.create(
    model="deepseek-chat",
    messages=[{"role": "user", "content": "Hello!"}]
)
print(response.choices[0].message.content)
```

**Anthropic SDK (Python)** — Anthropic 엔드포인트에서 `deepseek-chat` 모델을
쓰고 있다는 점에 주목하세요: CrossLink가 뒤에서 Anthropic → OpenAI → DeepSeek
번역을 수행합니다.

```python
import anthropic

client = anthropic.Anthropic(
    base_url="http://localhost",
    api_key="cl-your-api-key"
)

message = client.messages.create(
    model="deepseek-chat",
    max_tokens=1024,
    messages=[{"role": "user", "content": "Hello!"}]
)
print(message.content[0].text)
```

**Claude Code** — 환경변수 두 개로 CLI를 CrossLink로 향하게 하면, 라우팅되는
모든 모델이 Anthropic 프로토콜로 응답합니다. Anthropic 계정 불필요: DeepSeek,
Qwen, Ollama, OpenAI 모델이 네이티브 Claude 모델처럼 `/v1/messages`에
응답합니다.

```bash
export ANTHROPIC_BASE_URL=http://localhost
export ANTHROPIC_AUTH_TOKEN=cl-your-api-key
claude
```

### 기타 시작 방법

<details>
<summary><b>수동 Docker Compose 설치</b> — 스크립트가 대신 해주는 세 단계</summary>

최초 1회 `crosslink init`이 모든 시크릿(관리자 비밀번호, JWT 시크릿, 암호화 키,
게이트웨이 인증 키)을 생성해 compose가 읽는 `.env`에 작성합니다 — 게이트웨이는
기본 자격 증명으로는 부팅을 거부하므로 이 단계를 건너뛰지 마세요:

```bash
# 1. 게이트웨이 이미지 빌드
docker build -f deployments/docker/Dockerfile -t crosslink:local .

# 2. 최초 1회 초기화: 대화형; .env를 작성하고 생성된 시크릿을 출력합니다.
docker run --rm -it -v "$(pwd)":/host crosslink:local init -out /host/.env

# 3. 전체 시작 (첫 실행 시 프런트엔드 빌드)
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d
```

`.env`는 백업하세요: 마스터 암호화 키가 들어 있으며 **분실 시 복구할 수
없습니다**.

</details>

<details>
<summary><b>중국 네트워크</b> — 가속 clone과 CN Dockerfile</summary>

가속기로 clone
(`git clone https://gh-proxy.com/https://github.com/HotRiceNoodles/CrossLink.git`)하고
CN Dockerfile로 빌드하세요 (Go/npm 미러 사전 구성):

```bash
docker build -f deployments/docker/Dockerfile.cn -t crosslink:local .
# 이후 위의 2, 3단계 동일. 3단계에서는 CN 프런트엔드 Dockerfile 사용:
export FRONTEND_DOCKERFILE=deployments/docker/Dockerfile.frontend.cn
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d
```

베이스 이미지(`golang`, `node`, `postgres` 등) 풀이 타임아웃되면 먼저
`/etc/docker/daemon.json`에 registry mirror를 구성하세요. 전체 안내는
[배포 문서](docs/deployment.md)에 있습니다.

</details>

<a id="demo-mode"></a>
<details>
<summary><b>데모 모드</b> — 업스트림 비용 없이 CrossLink 체험</summary>

Mock 프로바이더(모델 `mock-sonnet` / `mock-gpt4`)와 내장 데모 키가 공개
`/demo` 체험 페이지를 구동합니다:

```bash
echo "DEMO_ENABLED=true" >> .env
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d
```

데모 API 키는 자동 생성되어 시작 시 로그에 출력됩니다
(`docker compose logs gateway | grep 'demo api key'`); `.env`에 `DEMO_API_KEY`를
설정하면 원하는 값으로 고정할 수 있습니다.

</details>

<details>
<summary><b>개발자 빠른 시작</b> — 체크아웃에서 바로 빌드</summary>

dev 구성은 `.env` 없이 체크아웃에서 바로 빌드합니다 — 단, 이 경우에도 게이트웨이는
환경변수로 실제 자격 증명을 요구합니다 (위 참고):

```bash
docker compose -f deployments/docker-compose.dev.yaml up --build
```

</details>

<details>
<summary><b>소스에서 빌드</b></summary>

```bash
git clone https://github.com/HotRiceNoodles/CrossLink.git
cd CrossLink
cp configs/config.example.yaml configs/config.yaml
# config.yaml에 데이터베이스와 Redis 설정을 입력
make build
./bin/crosslink
```

소스 실행 시 게이트웨이는 `:8080`에서 수신합니다 — 위 예시의 주소를
`http://localhost:8080`으로 바꾸세요.

</details>

---

## 몇 분 만의 마이그레이션

게이트웨이로 전환하는 것은 보통 키 재발급과 모든 클라이언트 설정 수정을 의미합니다.
CrossLink는 그렇지 않습니다:

- **기존 키를 그대로 가져오기** — 현재의 OpenAI / Anthropic / Gemini / Azure 키를
  관리 대시보드에 붙여넣으세요(배치 가져오기, 1회 최대 100개); 키 문자열은 바이트
  단위로 동일하게 유지되며, 재발급도 강제 로테이션도 없습니다
- **클라이언트는 한 줄만 변경** — `base_url`을 CrossLink로 가리키기만 하면 끝
- **재실행 가능한 설계** — 활성/비활성/로테이션된 키 전체에 대한 중복 감지로,
  가져오기 마법사를 다시 실행해도 절대 혼란이 생기지 않습니다
- **폐기 일정은 직접 정하기** — 가져온 각 키는 자신의 벤더를 기억하므로, 전환
  완료 후 어떤 구 플랫폼 키를 폐기해야 하는지 정확히 알 수 있습니다; 그 사이
  가져온 키는 강제 로테이션되지 않습니다
- **첫날부터 권한 제한** — 가져오기 시 키별 모델 허용 목록과 프로토콜 제한
  (OpenAI 전용 / Anthropic 전용)을 선택적으로 적용할 수 있어, 가져온 키가
  과도한 권한을 갖는 일이 없습니다

직접 키 환경에서 오든 다른 게이트웨이에서 오든 경로는 동일합니다: 프로바이더
키를 변경 없이 옮기고, 클라이언트 `base_url`을 전환하고, 구 플랫폼은 편할 때
정리하면 됩니다.

---

## 왜 CrossLink인가?

모든 LLM 프로바이더는 API 형식, 인증 방식, 기능 구성이 서로 다릅니다. 하나씩
맞춰 코드를 고치는 일은 번거롭고 오류가 잦으며, 벤더에 묶어버립니다.

CrossLink는 애플리케이션과 모든 LLM 프로바이더 사이의 **범용 어댑터**입니다:

- **단일 엔드포인트**: 코드는 OpenAI 또는 Anthropic 형식 중 하나로 단일 API와
  통신합니다
- **모든 프로바이더**: 요청은 OpenAI, Anthropic, Azure, DeepSeek, Qwen, Ollama,
  또는 모든 OpenAI 호환 서비스로 라우팅됩니다
- **양방향 번역**: OpenAI, Anthropic, OpenAI Responses API 간의 완전한 스트리밍
  SSE 변환 — 툴 사용과 확장 사고(extended thinking) 포함
- **분류 기반 복원력**: 페일오버는 눈먼 재시도가 아닙니다. 오류는 영구성(쿼터/
  빌링 — 1회 아웃, 긴 쿨다운)과 일시성(레이트 리밋 — 임계값 기반)으로 분류되어,
  재시도는 실제로 성공할 수 있는 곳에만 쓰입니다
- **관측 가능한 라우팅**: 모든 응답이 `x-crosslink-fallback-*` 헤더를 담고 있고,
  라우팅 통계 API가 설정-vs-실제 트래픽 분포를 보여줘 드리프트를 확인할 수
  있습니다

**대표적인 사용 사례:**

- 여러 프로바이더를 하나의 엔드포인트와 하나의 클라이언트 자격 증명 뒤로 통합
- Anthropic 프로토콜 클라이언트(Claude Code, Anthropic SDK)를 Anthropic 외
  모델을 포함한 모든 모델로 구동
- 클라이언트 수정 없이 직접 키 또는 기존 게이트웨이 환경에서 전환
  ([몇 분 만의 마이그레이션](#몇-분-만의-마이그레이션))
- 툴 단위 RBAC와 감사 로그로 MCP 툴 접근 중앙화
- 완전 오프라인 / 信创(신창) 환경 배포 (중국 국가 암호, 외부 캡차·텔레메트리
  의존 없음)

**일반적인 OpenAI 호환 게이트웨이와의 비교:**

| | CrossLink | 일반적인 게이트웨이 |
|---|---|---|
| 스트리밍 번역 OpenAI ↔ Anthropic ↔ Responses | ✅ 전 방향, 상태 머신 | 주로 OpenAI 형식 입출력만 |
| 페일오버 | 오류 분류 + 서킷 브레이커 | 눈먼 재시도 / HTTP 코드 기반 |
| 툴 단위 RBAC가 있는 MCP 게이트웨이 | ✅ | 드묾 |
| 기존 키로 마이그레이션 | ✅ 그대로 가져오기, 클라이언트는 `base_url`만 변경 | 게이트웨이 키 재발급 |
| 중국 국가 암호(SM2/SM3/SM4) + 에어갭 | ✅ HMAC-SM3 JWT 포함 | — |
| 기본 내장 관리 대시보드 + 플레이그라운드 | ✅ | 제각각 |

---

## 핵심 하이라이트

- **양방향 스트리밍 번역** — 실제 상태 머신(요청 단위 재작성이 아님)으로 OpenAI ↔
  Anthropic ↔ Responses API 전 방향 지원: thinking 블록, 부분 JSON 툴 인자,
  스트림 중간 토큰 카운팅. → [아키텍처](docs/architecture.md)
- **제로 키 마이그레이션** — 기존 프로바이더 키를 변경 없이 가져오기; 클라이언트는
  `base_url`만 전환. → [몇 분 만의 마이그레이션](#몇-분-만의-마이그레이션)
- **오류 분류 페일오버** — DB 기반 규칙 테이블이 영구성/일시성 오류를 구분;
  half-open single-flight 탐사로 불안정한 프로바이더 복귀 시 스탬피드 방지.
  → [라우팅 & 페일오버](docs/routing-and-failover.md)
- **툴 단위 RBAC가 있는 MCP 게이트웨이** — 전송 추상화, singleflight 캐싱된 툴
  발견, 암호화된 자격 증명, 키/팀/역할 단위 허용·차단 목록. → [MCP 게이트웨이](docs/mcp-gateway.md)
- **플러그인 레지스트리형 가드레일** — `RegisterEngine`으로 어떤 엔진이든(정규식,
  외부 API, 향후 ML) 추가 가능; block / log / mask 동작, 모델별 설정, fail-open
  또는 fail-closed. → [아키텍처](docs/architecture.md)
- **라우팅 투명성 + 자가 치유 카운터** — `x-crosslink-fallback-*` 헤더, 라우팅
  분포 API, 그리고 Redis Lua + TTL 하트비트로 (프로바이더, 모델)별 동시성/RPM
  제한 — 프로세스가 죽어도 프로바이더가 "바쁨" 상태에 갇히지 않습니다.
- **중국 국가 암호 + 에어갭 대응** — SM2/SM3/SM4 모드(HMAC-SM3 JWT 서명 포함)와
  자체 호스팅 슬라이더 CAPTCHA. reCAPTCHA/hCaptcha 의존 없음 — 信创 규정 준수를
  위한 완전 오프라인 배포 가능. → [배포](docs/deployment.md)

---

## 성능

실제 배포에서 측정(2026-12; 2 vCPU / 1.6GB 클라우드 머신에서 Docker Compose
전체 스택 실행 — 게이트웨이, nginx, PostgreSQL, Redis):

**기본 설정** (nginx `worker_connections=1024`):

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

\* 높은 수준의 지연시간 수치에는 부하 생성기 자체(공인망 위 수천 스레드)가
포함되어 있습니다 — 상대적 참고용으로만 보세요.

---

## 기능

### 핵심 게이트웨이

- **듀얼 프로토콜**: `/v1/chat/completions` (OpenAI)과 `/v1/messages` (Anthropic)를
  자동 양방향 번역과 함께 제공, 스트리밍 포함
- **멀티 프로바이더**: OpenAI, Anthropic, Azure OpenAI, DeepSeek, Qwen, Moonshot,
  Ollama 및 모든 OpenAI 호환 프로바이더
- **지능형 라우팅**: 6가지 전략 — 가중 랜덤, 라운드 로빈, 최소 지연, 최소 비용,
  최소 부하, 카나리 배포
- **자동 페일오버**: 서킷 브레이커가 있는 멀티 프로바이더 폴백 체인, 구성 가능한
  재시도 정책(지수/고정/선형 백오프), 오류 분류
- **응답 캐싱**: 모델별 TTL, gzip 압축, 사용자별 캐시 키 격리를 갖춘 Redis 기반 캐싱
- **비디오 생성**: `POST /v1/videos` — 상태 폴링과 콘텐츠 다운로드, 채팅과 동일한
  폴백 체인을 통과
- **프롬프트 템플릿**: `/admin/api/templates`에서 관리되는 템플릿 카탈로그;
  키 보유자는 `GET /v1/templates`로 확인 (메타데이터 + 바로 쓸 수 있는 curl 예시)

<p align="center">
  <img src="imgs/Provider.png" alt="프로바이더 및 모델 설정" width="720">
</p>
<p align="center"><em>프로바이더 & 모델 설정: 모델별 가중치, 우선순위, 가격, 라우팅 전략.</em></p>

### 보안 및 제어

- **레이트 리미팅**: 키별 RPM/TPM 제한, 전역 동시성 제어 (2000)
- **RBAC**: 프로바이더, 모델, API 키, MCP에 대한 역할 기반 접근 제어
- **예산 시행**: 키별·팀별 예산 한도를 게이트웨이에서 시행, 초과 시 자동 차단
  (예산 관리 콘솔: Enterprise)
- **가드레일**: 내장 엔진(키워드 필터, 길이 제한, 자동 시드 기본 규칙이 있는 자격
  증명 유출 감지) + 플러그형 `RegisterEngine` 레지스트리; block / log / mask 동작,
  관리 CRUD, 모델별 설정
- **범위 지정 PAT**: CI / 머신 접근용 개인 액세스 토큰, 읽기 전용 사용량·예산·
  상태 API 포함
- **SSRF 방호**: 아웃바운드 프로바이더 요청에 다이얼·리다이렉트 단계 방어
- **암호 유연성**: 표준(SHA-256/RSA/AES) 또는 중국 국가 암호(SM3/SM2/SM4)

### 관측 가능성

- **사용량 분석**: 토큰 사용량, 비용 추적(계층형 이미지 가격과 키별 가격 계수
  포함), 지연시간 지표, 캐시 히트율, 요청별 폴백/재시도 횟수
- **Prometheus 메트릭**: 모니터링용 내장 메트릭 엔드포인트
- **OpenTelemetry**: 분산 트레이싱 지원
- **구조화 로깅**: 요청 컨텍스트가 포함된 JSON 로그
- **내장 OpenAPI 스펙**: Postman 임포트와 SDK 코드 생성을 위한 `/openapi.json`
  기본 제공

### MCP 게이트웨이

- **Model Context Protocol**: HTTP/SSE 전송, 캐싱된 툴 발견, 헬스 체크
- **권한 관리**: 주체별(키, 팀, 역할) 툴 접근 제어 (허용/차단)
- **호출 로깅**: 월별 파티션과 자동 정리가 있는 완전한 툴 호출 로깅

<p align="center">
  <img src="imgs/MCP.png" alt="MCP 서버 관리" width="720">
</p>
<p align="center"><em>MCP 서버 관리: 전송 유형(HTTP/SSE/stdio), 상태, 서버별 구성을 갖춘 레지스트리.</em></p>

### 운영

- **Vue 3 관리 대시보드**: 프로바이더, 모델, 키, 사용량, MCP 관리용 내장 웹 UI
  ([CrossLink-UI-Standard](https://github.com/HotRiceNoodles/CrossLink-UI-Standard))
- **관리자 플레이그라운드**: 대시보드에서 실제 폴백 체인을 통해 채팅, 스트리밍,
  이미지 생성, TTS / 전사, 비디오, Responses API 테스트
- **무비용 데모 모드**: 선택적 mock 프로바이더 + 내장 데모 키로 업스트림 비용
  없이 공개 `/demo` 체험 페이지 구동
- **멀티 인스턴스**: Redis Pub/Sub 기반 프로바이더 레지스트리 동기화와 분산
  라운드 로빈
- **우아한 종료**: 5단계 드레인 — 진행 중 SSE 스트림 → HTTP 종료 → 워커 플러시 →
  백그라운드 고루틴 취소 → DB 정리
- **원커맨드 배포**: Docker Compose가 게이트웨이, 프런트엔드, PostgreSQL, Redis를
  한 번에 시작

---

## 아키텍처

<p align="center">
  <img src="imgs/Architecture.png" alt="CrossLink 아키텍처" width="720">
</p>

```
클라이언트 → 인증/RBAC/레이트리밋 → 라우트 리졸버 → FallbackEngine → 프로바이더 어댑터 → 업스트림 LLM
```

요청 흐름, 스트리밍 변환기 상태 머신, 폴백 엔진의 타임아웃 예산, 5단계 우아한
종료는 [아키텍처 문서](docs/architecture.md)를 참고하세요.

---

## API

게이트웨이는 OpenAI 호환(`/v1/chat/completions`, `/v1/models`)과 Anthropic
호환(`/v1/messages`) 엔드포인트, `/v1/videos`의 비디오 생성, `/mcp/:server`의
MCP 게이트웨이를 노출합니다. 임포트 가능한 OpenAPI 스펙이 `/openapi.json`으로
기본 제공됩니다 — Postman에 임포트하거나 SDK를 생성하세요. 요청/응답 형태, 오류
코드, `x-crosslink-fallback-*` 응답 헤더를 포함한 전체 참조는
[docs/api-reference.md](docs/api-reference.md)에 있습니다.

---

## 설정

모든 설정은 `configs/config.yaml`에 있습니다(모든 키는
[`configs/config.example.yaml`](configs/config.example.yaml) 참고). 모든 값은
`CL_` 접두사 환경변수로 재정의할 수 있습니다(예: `CL_DATABASE_HOST`,
`CL_REDIS_PORT`). 핵심 항목:

```yaml
database:            # PostgreSQL / KingbaseES
  host: localhost
  port: 5432
  user: crosslink
  password: crosslink
  dbname: crosslink

redis:
  host: localhost
  port: 6379

admin:
  username: admin
  password: changeme
  jwt_secret: "change-me-to-a-random-secret"

crypto:
  mode: standard    # standard (SHA-256/RSA/AES) 또는 gm (SM3/SM2/SM4)
```

프로바이더는 첫 실행 시 `configs/providers.yaml`에서 시드됩니다:

```yaml
providers:
  - name: deepseek
    adapter_type: openai_compatible
    base_url: https://api.deepseek.com/v1
    api_key: ${DEEPSEEK_API_KEY}
    models:
      - name: deepseek-chat
        provider_model: deepseek-chat
```

---

## 배포

최초 배포는 빠른 시작의 init 흐름을 따릅니다(위 참고); 이후 업데이트는:

```bash
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d --build   # 운영
```

중국 네트워크에서는 `deployments/docker/Dockerfile.cn`으로 게이트웨이 이미지를
빌드하고 `FRONTEND_DOCKERFILE=deployments/docker/Dockerfile.frontend.cn`을
export하세요 (Go/npm 미러 사전 구성).

또한 포함됨: `deployments/nginx/`의 운영 준비 완료 Nginx 설정(TLS, 보안 헤더,
SSE 스트리밍), 자동 HTTPS를 위한 Caddyfile, systemd 유닛, 그리고
`deployments/gm/`의 GmSSL/Nginx + TLCP를 갖춘 전용 GM(SM2/SM3/SM4) 배포.

→ 모든 옵션과 멀티 인스턴스 확장 안내는 [배포 문서](docs/deployment.md)를
참고하세요.

---

## 문서

- [아키텍처](docs/architecture.md) — 요청 흐름, 변환기 상태 머신, 폴백 엔진
- [라우팅 & 페일오버](docs/routing-and-failover.md) — 전략, 서킷 브레이커, 오류 분류
- [MCP 게이트웨이](docs/mcp-gateway.md) — 전송, 툴 단위 RBAC, 암호화된 자격 증명
- [API 참조](docs/api-reference.md) — 전체 엔드포인트 참조
- [배포](docs/deployment.md) — 모든 배포 변형
- [체인지로그](CHANGELOG.md) — 릴리스 이력

---

## 로드맵

CrossLink는 활발히 개발 중입니다. 현재 집중 영역:

- [x] 헬스 인지 라우팅이 있는 프로바이더 가드레일
- [x] 라우팅 분포 관측 (`/admin/api/routing/stats`)
- [x] 자가 치유 동시성 카운터 (TTL 하트비트)
- [x] OpenAI Responses API 번역 (스트림 + 비스트림) — 엔진과 플레이그라운드는
  Community에 포함; 공개 `/v1/responses` 라우트는 상용 에디션과 함께 제공
- [x] 자체 호스팅 슬라이더 CAPTCHA (에어갭 대응)
- [x] 커뮤니티 가드레일 엔진 (키워드 / 길이 / 자격 증명 감지) + 관리 CRUD
- [x] 내장 관리자 플레이그라운드 (채팅, 이미지, 오디오, 비디오, Responses)
- [x] 무비용 데모 모드 (mock 프로바이더 + 공개 `/demo` 페이지)
- [x] `/openapi.json` 내장 OpenAPI 스펙
- [x] 제로 키 마이그레이션: 기존 프로바이더 키를 그대로 가져오기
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
