# Cross-liveTranslate

**Windows/macOS** 실시간 자막 번역 앱입니다. 컴퓨터에서 흘러나오는 소리(또는 마이크 입력)를 실시간으로 받아
번역하고, 그 결과를 **영화 자막처럼 화면 위에 roll-up 오버레이**로 띄웁니다.

- 홈페이지: https://live-translate.zerolive.co.kr
- 내려받기: [macOS](https://live-translate.zerolive.co.kr/download/mac) · [Windows](https://live-translate.zerolive.co.kr/download/win) · [Windows 포터블](https://live-translate.zerolive.co.kr/download/win-portable)
- 릴리즈 노트: https://live-translate.zerolive.co.kr/releases ([GitHub Releases](https://github.com/leonardo204/Cross-liveTranslate/releases))

시스템 트레이 상주 앱으로, 창 없이 가볍게 동작합니다. 앱은 무료이고 계정이 없습니다. 번역은 이용자가 직접 발급받은
API 키(Google Gemini 또는 Soniox)로 이루어집니다.

> 이 저장소는 macOS 네이티브 앱 [`liveTranslate`](https://github.com/leonardo204/liveTranscript)(Swift/AppKit)를
> **Go + Wails v2** 기반 크로스플랫폼(Windows/macOS)으로 이식한 프로젝트입니다.
> 이식 방안·범위는 **[마스터 플랜(000)](specs/000-cross-platform-porting-plan.md)** 을 참조하세요.

---

## 번역 엔진

설정 > 모델에서 엔진을 고릅니다. 두 엔진 모두 제공사의 **모델 목록 API로 최신 모델을 자동 선택**하고, 특정 모델로 고정할 수도 있습니다.

| 엔진 | 결과물 | 특징 | 1시간 요금(앱 기준 어림) |
|---|---|---|---|
| **Google Gemini Live Translate** (기본) | <ul><li>번역 음성</li><li>번역 자막</li></ul> | <ul><li>기본 모델 `gemini-4-live-translate`</li><li>70개 넘는 언어</li><li>화자 전환은 무음 간격으로 추정</li></ul> | <ul><li>약 2.2달러</li></ul> |
| **Soniox 실시간 번역** | <ul><li>번역 자막</li></ul> | <ul><li>기본 모델 `stt-rt-v6`</li><li>실제 화자 구분</li><li>말한 언어 표시</li></ul> | <ul><li>약 0.26달러</li></ul> |

- **모델 자동 선택**
  - Gemini: `GET /v1beta/models`에서 이름에 `live-translate`가 있고 Live API(`bidiGenerateContent`)를 지원하는 모델 중 버전이 가장 높은 것을 고릅니다. 같은 버전이면 정식 모델이 프리뷰보다 앞섭니다.
  - Soniox: `GET /v1/models`에서 별칭이 아닌 실시간 모델(`stt-rt-vN`) 중 숫자가 가장 큰 것을 고릅니다.
  - 목록은 키별로 1시간 동안 다시 씁니다. 목록을 받지 못하면 코드의 기본값을 씁니다.
  - 관련 코드: `internal/gemini/models.go`, `internal/soniox/models.go`
- **용어집** (두 엔진 공통): 회의 설명, 자주 나오는 이름, 정해 둔 번역을 적어 둡니다.
  - Soniox: `context`로 전달합니다.
  - Gemini: 번역 지시문(`systemInstruction`)으로 바꿔 연결할 때 보냅니다. 정해 둔 번역을 대부분 따르지만 가끔 지키지 못할 수 있습니다.

---

## 주요 기능

- **시스템 오디오 직접 캡처(루프백)**: macOS는 Core Audio Process Tap, Windows는 WASAPI loopback으로 시스템 출력 오디오를 직접 캡처합니다. 가상 장치 설치나 화면 녹화 권한이 필요 없습니다.
- **다양한 입력 소스**: 시스템 오디오 루프백, 마이크, 가상 루프백 장치를 지원하며 자동 선택도 됩니다.
- **VAD(음성 활동 감지)**: 발화 구간만 전송해 API 비용을 줄입니다.
- **영화 자막식 roll-up 오버레이**: 최상위·클릭 통과 투명 창에 자막을 여러 줄로 누적해 위로 올리며 표시하고, 무음이면 자동으로 정리합니다.
- **자막 스타일 설정**: 폰트, 크기, 두께, 글자색, 외곽선, 글로우, 배경 박스, 정렬, 최대 줄 수를 실시간 미리보기로 조정합니다.
- **화자 구분 색상**: Soniox는 실제 화자 번호로, Gemini는 무음 간격과 질문·답변 전환으로 화자 전환을 추정해 두 색으로 번갈아 표시합니다. Soniox는 `[화자 2 · IT]`처럼 말한 사람과 언어도 붙입니다.
- **자막 위치**: 표시 모니터 선택, 상·중·하 세로 위치(드래그 이동, 저장)
- **원문 동시 표시** 토글(기본 꺼짐)
- **번역 음성 재생(Gemini)**: 번역 음성(24kHz)을 재생하고, 출력 장치 선택과 원래 소리 덕킹(자동 게인 보상)을 지원합니다.
- **자막 녹화**: 녹화를 켜는 즉시 파일을 만들고, 확정 자막을 `[HH:MM:SS] 원문 → 번역` 형식으로 저장합니다. 녹화를 끌 때 진행 중이던 마지막 문장까지 기록합니다.
- **실시간 비용 추정**: 세션 비용(전송·수신·합계 USD) 표시와 누적 비용 저장
- **무중단 재연결**: `sessionResumption`·`goAway` 핸드오버와 세션 한도 전 선제 재연결
- **자동 업데이트**: GitHub Releases와 minisign(Ed25519) 서명 검증 기반 앱 내 자동 업데이트

---

## 요구사항

- **Windows 10/11 (x64)** 또는 **macOS 12 이상**
- **API 키** (둘 중 하나)
  - Gemini: [Google AI Studio](https://aistudio.google.com)에서 발급
  - Soniox: [Soniox 콘솔](https://console.soniox.com)에서 발급
- 빌드: **Go 1.22+**, [Wails v2](https://wails.io) CLI (`~/go/bin/wails`), Node(프론트엔드 빌드)
- macOS→Windows 크로스빌드 시: `mingw-w64`(오디오 cgo 계층) 또는 GitHub Actions Windows 러너

---

## 빌드 & 실행

```bash
wails dev                                        # 개발 모드(핫리로드)
wails build                                       # 현재 플랫폼 빌드
wails build -platform darwin/universal            # macOS universal
wails build -platform windows/amd64               # Windows x64 (mac에서 크로스빌드)
```

빌드 시 버전 주입:

```bash
wails build -platform darwin/universal -ldflags "-X main.appVersion=<version>"
```

빠른 검증:

```bash
go build ./...                                    # 네이티브 컴파일
GOOS=windows GOARCH=amd64 go build ./...          # Windows 빌드 태그 검증
go vet ./... && go test ./...
```

---

## 릴리스 & 자동 업데이트

GitHub Releases에 `latest.json` 매니페스트와 플랫폼별 자산(macOS `.dmg`, Windows `.exe`·설치 파일)을 올리고,
각 자산은 **minisign(Ed25519)** 개인키로 서명합니다. 앱은 내장된 공개키로 내려받은 파일을 **실행 전에 검증**합니다.

```bash
scripts/release-cross-livetranslate.sh --version <x.y.z> --upload --notes "$(cat notes.md)"
# macOS universal 빌드 → 서명 → Apple 공증 → minisign → (mingw 있으면) Windows 빌드 → latest.json → GitHub 업로드
```

- 버전을 정하기 전에 GitHub에 같은 태그가 있는지 먼저 확인합니다(`git ls-remote --tags origin`). 스크립트는 같은 버전이 있으면 자산을 덮어씁니다.
- minisign 개인키는 저장소에 커밋하지 않습니다.

### 랜딩 릴리즈 노트 자동 반영

랜딩(`landing/`, Cloudflare Workers, https://live-translate.zerolive.co.kr)의 릴리즈 노트는 GitHub Releases 본문을 그대로 보여 줍니다.
릴리즈를 올리면 따로 할 일은 없습니다.

- GitHub webhook(`release` 이벤트)이 `POST /hooks/github`로 옵니다. Worker는 서명(`X-Hub-Signature-256`, 시크릿 `GITHUB_WEBHOOK_SECRET`)을 확인하고, 본문에 든 릴리즈를 KV(`RELEASES`)에 반영합니다. 릴리즈를 고치거나 지워도 반영됩니다.
- webhook이 빠졌을 때를 대비해 cron(6시간마다)이 GitHub API로 전체 목록을 다시 받습니다. API 한도에 걸리면 기존 목록을 그대로 둡니다(시크릿 `GITHUB_TOKEN`을 넣으면 한도가 늘어납니다).
- 화면: 랜딩 `#releases`(최근 3개), `/releases`(전체)
- 릴리즈 노트는 `제목 줄` + `- 항목` 형식으로 쓰면 소제목과 목록으로 표시됩니다.
- 관련 코드: `landing/src/releases.ts`

---

## 설정

- **번역 엔진·모델**: Gemini 또는 Soniox, 모델은 자동(최신) 또는 고정
- **API 키**: OS 자격증명 저장소(macOS Keychain / Windows Credential Manager)에 저장합니다(평문 보관 금지).
- **용어집**: 회의 설명, 이름, 정해 둔 번역(두 엔진 공통)
- **번역 대상 언어**: 기본 `ko`(한국어), BCP-47 코드로 변경. 소스 언어는 자동 감지.
- **입력 소스**: 자동 / 시스템 오디오 루프백 / 특정 장치.
- **VAD**: on/off.
- **자막 스타일·위치·원문 표시·음성 재생·덕킹·녹화·비용·자동 업데이트**: 설정 창에서 조정.

---

## 문서

- **[마스터 플랜 (000)](specs/000-cross-platform-porting-plan.md)**: 이식 방안·기능 패리티 매트릭스·로드맵·빌드/배포·리스크
- [설계 스펙 (001)](specs/001-liveTranslate-design.md): 전체 아키텍처, 마일스톤, 비용 계획
- [Gemini Live & 오디오 (002)](specs/002-gemini-live-translate-and-audio.md): Live Translate 사용법, 오디오 피드백 루프 차단
- [번역 파이프라인 추상화 (004)](specs/004-translation-pipeline-architecture.md): Provider/Stage 파이프라인 + reconciler 불변식
- [모델 카탈로그 + 설정 (005)](specs/005-model-catalog-and-settings.md): 모델 레지스트리 + 능력 기반 UI
- [자막 표시 아키텍처 (008)](specs/008-subtitle-rendering-architecture.md): roll-up + heartbeat 무음 처리 + 글로우 클립 렌더

---

## 비용 안내

- **Gemini Live Translate**: 오디오 입력 $3.50 / 1M tokens, 오디오 출력 $21.00 / 1M tokens(초당 25토큰, 분당 약 $0.0368)이며,
출력 오디오는 재생하지 않아도 생성·과금됩니다. **무음도 과금**되므로 VAD로 발화 구간만 전송해 비용을 절감합니다.
- **Soniox**: 앱 설정 화면 기준 1시간 약 0.26달러입니다.
- 앱의 비용 HUD와 설정의 누적 비용 표시로 사용량을 확인하세요.

---

## 라이선스

[MIT License](LICENSE)로 공개합니다. 자유롭게 사용, 수정, 배포할 수 있으며 저작권 표시와 라이선스 문구를 함께 포함해야 합니다.
