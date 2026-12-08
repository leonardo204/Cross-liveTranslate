package main

// settings.go — U1: 설정 창(`-role settings`) 프로세스의 백엔드.
//
// 원본 liveTranslate는 제어 HUD(FloatingPanel)와 설정 창(NSWindow 760×580,
// "liveTranslate 설정")이 완전히 별개의 창이다. Wails는 프로세스당 단일 WebviewWindow만
// 허용하므로, 단일 바이너리를 `-role settings`로 재실행해 설정 창을 별도 프로세스로 띄운다.
//
// 프로세스 관계(specs/013-ui-parity-rewrite.md):
//   - controller(메인)가 settings 자식을 StartHidden으로 spawn·감독한다.
//   - 트레이 "설정…" 또는 HUD 설정 버튼 → controller.ShowSettings() → settings 자식 stdin으로
//     control("show") 신호 → settings가 runtime.WindowShow.
//   - 설정 단일 소스는 settings.json(파일). settings 프로세스가 config.Load/Save를 직접 하고
//     (원자적 쓰기), 저장 시 stdout으로 control("changed")를 controller에 알린다 → controller가
//     reload+반영(provider/selection/audio/style). 파일이 단일 소스라 프로세스 분리에도 정합.
//
// 이 파일은 SettingsAPI(설정 창 프론트가 호출하는 바인딩) + 제어 채널(stdin control 수신,
// stdout "changed" 송신)을 정의한다. U1은 계약 확정이 목표이며, 픽셀 정합 폼은 U3에서 재작성한다.

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"cross-livetranslate/internal/activation"
	"cross-livetranslate/internal/audio"
	"cross-livetranslate/internal/config"
	"cross-livetranslate/internal/display"
	"cross-livetranslate/internal/gemini"
	"cross-livetranslate/internal/ipc"
	"cross-livetranslate/internal/permission"
	"cross-livetranslate/internal/reveal"
	"cross-livetranslate/internal/soniox"
	"cross-livetranslate/internal/txlog"

	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// ModelInfo describes a selectable translation model (설정 창 모델 카탈로그).
// U1은 Gemini Live 1개만 노출한다(온디바이스 경로 미지원 — specs/000).
type ModelInfo struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Engine          string `json:"engine"`
	ModelIdentifier string `json:"modelIdentifier"`
}

// LogFolder 는 설정 창 "문제 보고"가 보여주는 로그 폴더 하나다.
//
//	Kind  — 폴더 열기 요청 시 되돌려 보내는 식별자("diag" | "app").
//	Label — 사람이 읽는 이름.
//	Dir   — 폴더 절대경로(없을 수도 있다 — 아직 한 번도 안 쓴 경우).
//	Note  — 그 폴더에 무엇이 들어 있는지 한 줄 설명.
//	Size  — 폴더 안 파일 크기 합(바이트). 첨부 전에 크기를 가늠할 수 있게 한다.
//	Exists — 폴더가 실제로 있는지. false면 프론트가 "아직 기록 없음"으로 표시한다.
type LogFolder struct {
	Kind   string `json:"kind"`
	Label  string `json:"label"`
	Dir    string `json:"dir"`
	Note   string `json:"note"`
	Size   int64  `json:"size"`
	Exists bool   `json:"exists"`
}

// PermissionInfo carries OS permission states for the 권한 카테고리.
// Microphone은 AVCaptureDevice 실측(permission.MicStatus 문자열), ScreenRecording은
// 사전 조회 API가 없어 항상 "unknown"(원본 systemAudio와 동일).
type PermissionInfo struct {
	Microphone string `json:"microphone"` // notDetermined|authorized|denied|restricted|unknown
	// SystemAudio: 시스템 오디오 캡처(Core Audio Process Tap) 권한/가용성.
	// authorized(사용 가능) | denied(권한 필요) | restricted(macOS 14.4 미만 미지원).
	// tap 경량 프로브(audio.SystemTapStatus)로 실측한다.
	SystemAudio string `json:"systemAudio"`
	// ScreenRecording: 하위호환 유지(프론트 구버전). SystemAudio와 동일 값을 채운다.
	ScreenRecording string `json:"screenRecording"`
}

// SettingsAPI is the Wails-bound struct for the settings window
// (frontend: window.go.main.SettingsAPI.<Method>). 설정 창 프론트(U3)가 사용하는
// 완전한 바인딩 계약을 정의한다. 파이프라인은 소유하지 않으며(그것은 controller),
// 설정 파일 Load/Save + API 키 + 디바이스/모델/버전 조회만 담당한다.
type SettingsAPI struct {
	ctx  context.Context
	app  *App       // 버전/업데이트 위임용(App도 이 프로세스에 바인드됨).
	out  *os.File   // controller가 읽는 제어 채널(stdout). control 신호 송신.
	outM sync.Mutex // out(stdout) 단일 writer 규율 — 바인딩 메서드들이 서로 다른 goroutine에서
	// 호출될 수 있어 control 라인의 인터리브를 막는다.
}

// newSettingsAPI creates the settings-window binding backed by stdout control.
func newSettingsAPI(app *App) *SettingsAPI {
	return &SettingsAPI{app: app, out: os.Stdout}
}

// setCtx captures the Wails runtime context (OnStartup).
func (s *SettingsAPI) setCtx(ctx context.Context) { s.ctx = ctx }

// notifyChanged tells the controller (our parent) that settings.json changed so
// it reloads + applies (provider/selection/audio/style). Best-effort(로그 없음 —
// controller가 죽었으면 stdout write가 실패해도 무해).
func (s *SettingsAPI) notifyChanged() {
	s.sendControl("changed")
}

// sendControl writes one control command to the controller (stdout) under outM
// (단일 writer 규율). Best-effort — controller가 죽었으면 write 실패해도 무해.
func (s *SettingsAPI) sendControl(cmd string) {
	if s.out == nil {
		return
	}
	s.outM.Lock()
	defer s.outM.Unlock()
	_ = ipc.WriteControl(s.out, ipc.ControlMsg{Cmd: cmd})
}

// ResetHUDPosition asks the controller to move 제어 HUD back to its default spot
// (주 화면 우상단). 설정 창의 "위치 리셋" 버튼이 호출한다. HUD 창은 controller 프로세스가
// 소유하므로 여기서는 control 신호만 보낸다.
func (s *SettingsAPI) ResetHUDPosition() { s.sendControl("hud-reset") }

// SetTestSubtitle toggles the '테스트 자막 표시'(고정 미리보기) preview. 설정 파일에
// 저장하지 않는 일시 상태이며(앱 재시작 시 off), controller에 test-subtitle-on/off control을
// 보내 오버레이에 샘플 자막을 표시/해제하게 한다. 실제 표시 여부(번역 중이면 무시)는
// controller가 판정한다(원본 AppState.setTestSubtitle의 !isRunning 가드 이식).
func (s *SettingsAPI) SetTestSubtitle(on bool) {
	if on {
		s.sendControl("test-subtitle-on")
	} else {
		s.sendControl("test-subtitle-off")
	}
}

// -----------------------------------------------------------------------------
// Settings + API-key (U3 폼이 사용하는 계약)
// -----------------------------------------------------------------------------

// GetSettings returns the current persisted settings (파일 단일 소스에서 로드).
func (s *SettingsAPI) GetSettings() config.Settings {
	cfg, err := config.Load()
	if err != nil {
		return config.DefaultSettings()
	}
	return cfg
}

// SaveSettings validates, persists settings.json, and signals the controller to
// reload+apply. 반환 에러는 저장 실패 시에만.
func (s *SettingsAPI) SaveSettings(cfg config.Settings) error {
	cfg = normalizeSettings(cfg)
	if err := cfg.Save(); err != nil {
		return err
	}
	s.notifyChanged()
	return nil
}

// SaveAPIKey stores(or clears, when empty) the Gemini API key in the OS keyring.
// 키는 settings.json이 아니라 keyring에만 저장된다. controller가 키 상태를 갱신하도록 신호.
func (s *SettingsAPI) SaveAPIKey(key string) error {
	if err := config.SaveAPIKey(key); err != nil {
		return err
	}
	s.notifyChanged()
	return nil
}

// TestAPIKey verifies a key and returns "" on success or a user-facing(키 비포함)
// error message. 키 값은 결코 로그/반환값에 노출하지 않는다.
//
// 입력칸이 비어 있으면 **저장된 키**(환경변수 → OS 자격증명 저장소)로 검사한다.
// 보안상 저장된 키는 화면에 표시하지 않으므로 앱을 켜면 입력칸이 늘 비어 있는데, 예전에는
// 그 빈 값을 그대로 검사해 "API 키가 비어 있습니다"가 떴다. 사용자는 멀쩡히 저장돼 있는 키가
// 사라진 것으로 오해하고 지운 뒤 다시 입력했다(실제 관측된 문제).
func (s *SettingsAPI) TestAPIKey(key string) string {
	if strings.TrimSpace(key) == "" {
		stored, err := config.APIKey()
		if err != nil || strings.TrimSpace(stored) == "" {
			return "저장된 키가 없습니다. 키를 입력한 뒤 다시 시도하세요"
		}
		key = stored
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := config.TestAPIKey(ctx, key); err != nil {
		return err.Error()
	}
	return ""
}

// HasAPIKey reports whether a usable Gemini API key exists (env 또는 keyring).
func (s *SettingsAPI) HasAPIKey() bool { return config.HasAPIKey() }

// KeySourceLabel returns a human-readable API-key source (환경변수/키체인/없음).
func (s *SettingsAPI) KeySourceLabel() string {
	if os.Getenv(config.APIKeyEnv) != "" {
		return "환경변수"
	}
	if config.HasAPIKey() {
		return "키체인"
	}
	return "없음"
}

// SaveEngineAPIKey stores (빈 값이면 삭제) the API key of the given engine
// ("gemini" | "soniox"). 저장 후 controller 에 reload 신호를 보내 바로 쓰이게 한다.
func (s *SettingsAPI) SaveEngineAPIKey(engine, key string) error {
	if err := config.SaveEngineAPIKey(engine, key); err != nil {
		return err
	}
	s.notifyChanged()
	return nil
}

// TestEngineAPIKey verifies the engine's key. 입력칸이 비면 저장된 키로 검사한다(TestAPIKey 와
// 같은 규칙). 성공이면 "", 실패면 사용자에게 보여 줄 문장(키 비포함)을 돌려준다.
func (s *SettingsAPI) TestEngineAPIKey(engine, key string) string {
	if strings.TrimSpace(key) == "" {
		stored, err := config.EngineAPIKey(engine)
		if err != nil || strings.TrimSpace(stored) == "" {
			return "저장된 키가 없습니다. 키를 입력한 뒤 다시 시도하세요"
		}
		key = stored
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := config.TestEngineAPIKey(ctx, engine, key); err != nil {
		return err.Error()
	}
	return ""
}

// EngineKeySourceLabel returns 환경변수 | 키체인 | 없음 for the engine's key.
func (s *SettingsAPI) EngineKeySourceLabel(engine string) string {
	return config.EngineKeySource(engine)
}

// -----------------------------------------------------------------------------
// Devices / models / permissions / version (U3 폼이 사용하는 계약)
// -----------------------------------------------------------------------------

// ListInputDevices enumerates capture devices for the 입력 카테고리 picker.
func (s *SettingsAPI) ListInputDevices() []audio.DeviceInfo {
	devs, err := audio.EnumerateDevices()
	if err != nil {
		return []audio.DeviceInfo{}
	}
	return devs
}

// ListOutputDevices enumerates output devices for the 오디오 카테고리 picker.
// U1: 출력 디바이스 열거 백엔드가 아직 없어 빈 목록을 반환한다(시스템 기본 출력 사용).
func (s *SettingsAPI) ListOutputDevices() []audio.DeviceInfo {
	return []audio.DeviceInfo{}
}

// RefreshDevices is a hook for the UI to force device re-enumeration.
// U1은 열거가 무상태(매 호출 실측)라 별도 캐시 무효화가 필요 없어 no-op이다.
func (s *SettingsAPI) RefreshDevices() {}

// ListScreens enumerates connected monitors for the 자막 "표시 화면" picker so it
// can show real display names(예: "Built-in Retina Display") instead of index
// labels. 반환 Index는 overlay.Apply(monitorIndex) 및 Position.MonitorIndex와
// 동일한 [NSScreen screens] 순서라, 사용자가 고른 화면에 오버레이가 정확히 뜬다.
// 열거 실패/미지원 플랫폼이면 빈 목록을 반환한다(프론트는 "자동 (주 화면)"만 표시).
func (s *SettingsAPI) ListScreens() []display.ScreenInfo {
	screens, err := display.ListScreens()
	if err != nil || screens == nil {
		return []display.ScreenInfo{}
	}
	return screens
}

// OpenSystemSettings opens the macOS Privacy & Security pane for the given
// permission (원본 PermissionHelper deep link 이식). pane: "microphone" |
// "screencapture" | "privacy". NSWorkspace openURL을 쓰는 permission.OpenPrivacyPane에
// 위임한다 — 서명된 번들 안에서 exec("open")보다 확실히 열린다(원본과 동일 경로).
// 비-darwin OS에서는 no-op(마이크/화면 캡처 pane은 macOS 전용 개념).
func (s *SettingsAPI) OpenSystemSettings(pane string) {
	permission.OpenPrivacyPane(pane)
}

// Models returns the model catalog (U1: Gemini Live 1개).
func (s *SettingsAPI) Models() []ModelInfo {
	return []ModelInfo{
		{
			ID:              config.EngineGemini,
			Name:            "Gemini Live Translate",
			Engine:          "geminiLive",
			ModelIdentifier: config.GeminiModel,
		},
		{
			ID:              config.EngineSoniox,
			Name:            "Soniox 실시간 번역",
			Engine:          "soniox",
			ModelIdentifier: soniox.DefaultModel,
		},
	}
}

// GeminiModelList 는 설정 창 "Gemini 모델" 목록이다(필드 뜻은 SonioxModelList 와 같다).
type GeminiModelList struct {
	Models []gemini.ModelEntry `json:"models"`
	Latest string              `json:"latest"`
	Error  string              `json:"error"`
}

// GeminiModels fetches the Live translate model list with the stored Gemini key.
// 실패해도 오류를 던지지 않고 Error 에 사람이 읽을 문장을 담는다(키 비포함).
func (s *SettingsAPI) GeminiModels() GeminiModelList {
	key, err := config.EngineAPIKey(config.EngineGemini)
	if err != nil || strings.TrimSpace(key) == "" {
		return GeminiModelList{Latest: config.GeminiModel, Error: "Gemini 키를 저장하면 모델 목록을 불러옵니다"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	models, err := gemini.FetchTranslateModels(ctx, key)
	if err != nil {
		return GeminiModelList{Latest: config.GeminiModel, Error: "모델 목록을 불러오지 못했습니다(네트워크나 키를 확인하세요)"}
	}
	return GeminiModelList{Models: models, Latest: gemini.LatestModel(models)}
}

// SonioxModelList 는 설정 창 "Soniox 모델" 목록이다.
//
//	Models — 이 키로 쓸 수 있는 실시간 모델(최신순).
//	Latest — 자동으로 고를 때 쓰는 모델 id.
//	Error  — 목록을 받지 못한 이유(키 없음·네트워크). 비어 있으면 성공.
type SonioxModelList struct {
	Models []soniox.ModelEntry `json:"models"`
	Latest string              `json:"latest"`
	Error  string              `json:"error"`
}

// SonioxModels fetches the real-time model list with the stored Soniox key.
// 실패해도 오류를 던지지 않고 Error 에 사람이 읽을 문장을 담는다(키 비포함).
func (s *SettingsAPI) SonioxModels() SonioxModelList {
	key, err := config.EngineAPIKey(config.EngineSoniox)
	if err != nil || strings.TrimSpace(key) == "" {
		return SonioxModelList{Latest: soniox.DefaultModel, Error: "Soniox 키를 저장하면 모델 목록을 불러옵니다"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	models, err := soniox.FetchRealtimeModels(ctx, key)
	if err != nil {
		return SonioxModelList{Latest: soniox.DefaultModel, Error: "모델 목록을 불러오지 못했습니다(네트워크나 키를 확인하세요)"}
	}
	return SonioxModelList{Models: models, Latest: soniox.LatestModel(models)}
}

// DirPickResult 는 폴더 선택 창의 결과다. 프론트가 "취소"와 "열지 못함"을 구분해야
// 하기 때문에 빈 문자열 하나로 뭉뚱그리지 않는다 — 예전에는 둘 다 ""였고, 실패해도
// 버튼을 눌러도 아무 일이 없는 것처럼 보였다(실제 사용자가 4분간 69번 눌렀다).
type DirPickResult struct {
	Dir       string `json:"dir"`       // 선택한 절대경로(취소/실패면 빈 문자열).
	Cancelled bool   `json:"cancelled"` // 사용자가 창을 닫았다 — 조용히 끝내면 된다.
	Error     string `json:"error"`     // 창을 열지 못한 이유(사용자에게 보여줄 문장).
}

// existingAncestor 는 dir 에서 위로 거슬러 올라가며 **실제로 있는** 폴더를 찾는다.
//
// # 왜 필요한가
//
// Wails 의 OpenDirectoryDialog 는 시작 위치로 준 폴더가 없으면 창을 아예 띄우지 않고
// 오류를 돌려준다(pkg/runtime/dialog.go 의 DirExists 검사). 저장해 둔 녹화 폴더가
// 지워지거나 옮겨졌다면(OneDrive 경로에서 실제로 관측됨) 버튼이 영영 먹통이 된다.
// 그래서 있는 상위 폴더를 찾아 그곳에서 창을 연다. 끝까지 없으면 빈 문자열을 돌려주고,
// 호출부가 시작 위치 없이 창을 연다 — **어떤 경우에도 창은 뜬다.**
func existingAncestor(dir string) string {
	dir = strings.TrimSpace(dir)
	for i := 0; dir != "" && i < 64; i++ { // i: 심볼릭 링크 등으로 인한 무한 루프 방어.
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir { // 루트("/" · "D:\\")까지 올라왔다.
			return ""
		}
		dir = parent
	}
	return ""
}

// ChooseRecordingDir opens the native folder picker for the 자막 녹화 저장 폴더
// (원본 SettingsWindow의 NSOpenPanel 등가).
//
// 프론트가 쓰던 window.prompt는 Wails(WKWebView)가 패널을 구현하지 않아 창이 뜨지 않고
// 곧바로 null을 돌려준다 — 버튼을 눌러도 아무 일도 일어나지 않던 원인이라 이 바인딩으로 대체한다.
//
// 시작 위치는 현재 저장된 폴더 → 없으면 그 상위 폴더 → 그것도 없으면 문서 폴더 순으로
// 고른다. 마지막까지 없으면 시작 위치를 비워 OS 기본 위치에서 연다.
func (s *SettingsAPI) ChooseRecordingDir(current string) DirPickResult {
	if s.ctx == nil {
		return DirPickResult{Error: "설정 창이 아직 준비되지 않았습니다 — 잠시 뒤 다시 눌러 주세요"}
	}

	start := existingAncestor(current)
	if start == "" {
		if home, err := os.UserHomeDir(); err == nil {
			start = existingAncestor(filepath.Join(home, "Documents"))
		}
	}
	if start != current {
		log.Printf("[settings] 폴더 선택 시작 위치를 %q 대신 %q 로 연다(원래 경로가 없다)", current, start)
	}

	dir, err := wruntime.OpenDirectoryDialog(s.ctx, wruntime.OpenDialogOptions{
		Title:                "자막 녹화 저장 폴더 선택",
		DefaultDirectory:     start,
		CanCreateDirectories: true,
	})
	if err != nil {
		log.Println("[settings] 폴더 선택 실패:", err)
		return DirPickResult{Error: "폴더 선택 창을 열지 못했습니다 — 다시 시도해 주세요"}
	}
	if strings.TrimSpace(dir) == "" {
		return DirPickResult{Cancelled: true} // 사용자가 창을 닫았다.
	}
	return DirPickResult{Dir: dir}
}

// DirExists reports whether path is an existing directory. 설정 창이 저장된 녹화 폴더가
// 아직 있는지 확인해 "폴더 없음"을 알리는 데 쓴다(없으면 녹화 시작 시 자동으로 만든다).
func (s *SettingsAPI) DirExists(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// PermissionStatus returns OS permission states (원본 PermissionHelper 실이식).
//   - Microphone: AVCaptureDevice 실측 상태(notDetermined|authorized|denied|
//     restricted|unknown). 프론트가 한국어 라벨(미요청/허용됨/거부됨/제한됨/확인불가)로 매핑.
//   - ScreenRecording: 원본 시스템 오디오 캡처와 동일하게 사전 조회 API가 없어 항상
//     "unknown"(첫 캡처 시 OS 프롬프트). 무상태 조회라 프론트가 재호출하면 최신값이 반영된다.
func (s *SettingsAPI) PermissionStatus() PermissionInfo {
	sysAudio := audio.SystemTapStatus()
	return PermissionInfo{
		Microphone:      string(permission.MicrophoneStatus()),
		SystemAudio:     sysAudio,
		ScreenRecording: sysAudio, // 하위호환(구 프론트가 screenRecording 참조).
	}
}

// LogFolders returns the two log locations shown in 설정 > 일반 > 문제 보고.
//
//   - diag(진단 기록) — 오디오부터 자막까지의 인과 사슬(internal/txlog). 번역이 이상하게
//     동작한 이유를 여기서 찾는다.
//   - app(실행 기록)  — 프로세스 로그. 앱이 꺼지거나 켜지지 않는 문제를 여기서 찾는다.
//
// 폴더가 아직 없어도 경로는 돌려준다(프론트가 "아직 기록 없음"으로 표시).
func (s *SettingsAPI) LogFolders() []LogFolder {
	out := make([]LogFolder, 0, 2)

	diag := LogFolder{
		Kind:  "diag",
		Label: "진단 기록",
		Note:  "번역이 어떻게 동작했는지 순서대로 남습니다. 자막이 이상할 때 이 파일을 보냅니다.",
	}
	if dir, err := txlog.Dir(); err == nil {
		diag.Dir = dir
		diag.Size, diag.Exists = folderSize(dir)
	}
	out = append(out, diag)

	app := LogFolder{
		Kind:  "app",
		Label: "실행 기록",
		Note:  "앱이 켜지고 꺼지는 과정이 남습니다. 앱이 갑자기 종료될 때 이 파일을 보냅니다.",
	}
	if dir, err := logDirPath(); err == nil {
		app.Dir = dir
		app.Size, app.Exists = folderSize(dir)
	}
	out = append(out, app)

	return out
}

// OpenLogFolder opens one of the log folders in Finder/탐색기. kind는 LogFolders가 준 값이다.
// 폴더가 아직 없으면 만들어서 연다 — 빈 폴더라도 열리는 편이 "아무 반응 없음"보다 낫다.
func (s *SettingsAPI) OpenLogFolder(kind string) {
	var (
		dir string
		err error
	)
	switch kind {
	case "diag":
		dir, err = txlog.Dir()
	case "app":
		dir, err = logDirPath()
	default:
		log.Println("[settings] 알 수 없는 로그 폴더:", kind)
		return
	}
	if err != nil {
		log.Println("[settings] 로그 폴더 경로 확인 실패:", err)
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Println("[settings] 로그 폴더 생성 실패:", err)
		return
	}
	if err := reveal.Folder(dir); err != nil {
		log.Println("[settings] 로그 폴더 열기 실패:", err)
	}
}

// folderSize 는 폴더 안 **파일들**의 크기 합과 폴더 존재 여부를 돌려준다(하위 폴더는 훑지
// 않는다 — 로그 폴더는 평평하고, 깊이 들어가면 큰 트리에서 창이 느려진다).
func folderSize(dir string) (int64, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, false
	}
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return total, true
}

// CurrentVersion returns the running application version (설정 일반 카테고리).
func (s *SettingsAPI) CurrentVersion() string { return appVersion }

// InstallUpdate requests the controller(본체) to run the self-update install. 설정
// 프로세스에서 직접 App.DownloadAndInstallUpdate를 부르면 settings만 종료되고 본체가
// 살아남아 스왑/재실행이 실패한다. control("install-update")로 controller에 위임해
// 앱 전체가 종료·교체·재실행되게 한다.
func (s *SettingsAPI) InstallUpdate() { s.sendControl("install-update") }

// CheckUpdate delegates to the shared updater (App.CheckUpdate) so the settings
// window can trigger an update check without duplicating the pipeline.
func (s *SettingsAPI) CheckUpdate() (*UpdateInfo, error) {
	return s.app.CheckUpdate()
}

// ResetAll restores default settings(파일)을 되돌리고, includeAPIKey면 keyring 키도 삭제한다.
// 저장 후 controller에 reload 신호를 보낸다.
func (s *SettingsAPI) ResetAll(includeAPIKey bool) error {
	def := config.DefaultSettings()
	if err := def.Save(); err != nil {
		return err
	}
	if includeAPIKey {
		if err := config.SaveAPIKey(""); err != nil {
			return err
		}
	}
	s.notifyChanged()
	return nil
}

// -----------------------------------------------------------------------------
// control channel (stdin: controller → settings, stdout: settings → controller)
// -----------------------------------------------------------------------------

// runSettingsControlLoop reads control commands from the controller (stdin) and
// applies them to the settings window: show/hide/quit. stdin EOF(controller 종료)면
// 설정 프로세스도 종료한다. 별도 goroutine에서 구동한다.
func runSettingsControlLoop(ctx context.Context) {
	// 창 닫기(X)/Cmd+H로 앱이 숨겨지면 Dock 아이콘을 내린다. Wails의 HideWindowOnClose는
	// 창 닫기에서 [NSApp hide:]만 부르고 Go 콜백을 주지 않으므로, 원본의
	// windowWillClose(→ .accessory 복귀)는 이 알림 옵저버로만 재현할 수 있다.
	activation.WatchHide()

	ipc.Dispatch(os.Stdin, ipc.Handler{
		OnControl: func(m ipc.ControlMsg) {
			switch m.Cmd {
			case "show":
				// 원본 SettingsWindowController.show(): accessory 앱이라 창을 앞으로
				// 가져오려면 잠시 regular로 올린다(이때만 Dock 아이콘이 보인다).
				activation.Set(activation.Regular)
				wruntime.WindowShow(ctx)
				wruntime.WindowUnminimise(ctx)
				wruntime.WindowSetAlwaysOnTop(ctx, true)
				wruntime.WindowSetAlwaysOnTop(ctx, false)
				// 창이 숨어 있는 동안 트레이 메뉴나 닫기(X)로 제어 HUD 표시 상태가 바뀌었을
				// 수 있다. 프론트가 settings.json을 다시 읽게 해 화면과 실제를 맞춘다.
				wruntime.EventsEmit(ctx, "settings:reload")
			case "hide":
				wruntime.WindowHide(ctx)
				// 보이는 창이 없어졌으니 Dock 아이콘도 내린다(상시 노출 방지).
				activation.Set(activation.Accessory)
			case "quit":
				wruntime.Quit(ctx)
			case "reload":
				// controller가 스스로 settings.json을 고쳤다(제어 HUD 자리·녹화 토글 등).
				// 열려 있는 설정 창이 옛 값을 되쓰지 않도록 파일을 다시 읽게 한다.
				wruntime.EventsEmit(ctx, "settings:reload")
			case "running-on":
				// 번역 실행 중 — '테스트 자막 표시' 토글을 비활성화하도록 프론트에 통지.
				wruntime.EventsEmit(ctx, "running:update", true)
			case "running-off":
				// 번역 정지 — '테스트 자막 표시' 토글을 다시 활성화하도록 프론트에 통지.
				wruntime.EventsEmit(ctx, "running:update", false)
			}
		},
	})
	// stdin closed → parent(controller) exited. Tear down this child.
	wruntime.Quit(ctx)
}
