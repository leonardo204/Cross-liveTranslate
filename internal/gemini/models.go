package gemini

// models.go — Gemini Live Translate 모델 목록 조회와 사용할 모델 결정.
//
// Google은 번역 모델을 낼 때마다 이름을 바꾼다(gemini-3.5-live-translate-preview →
// gemini-4-live-translate …). 이름을 코드에 박아 두면 새 모델이 나올 때마다 앱을 다시 배포해야
// 하므로, GET /v1beta/models 로 목록을 받아 고른다.
//
//   - 목록에서 이름에 "live-translate"가 들어 있고 bidiGenerateContent(Live API)를 지원하는
//     모델만 번역 모델로 본다. 일반 Live 대화 모델(gemini-4-live 등)은 translationConfig를
//     받지 않으므로 제외한다.
//   - 최신 판정: 이름의 버전 숫자(3.5, 4 …)가 큰 순서. 같은 버전이면 정식(stable)을 프리뷰보다 앞에 둔다.
//   - 설정값(pinned)이 비어 있으면 "자동": 목록의 최신 모델을 쓴다.
//   - 설정값이 있으면 그 모델을 쓴다. 단, 목록을 받았는데 그 모델이 없으면(폐지) 최신 모델로 돌린다.
//   - 목록을 못 받으면(네트워크·키 문제) 설정값 또는 config.GeminiModel 을 쓴다.
//
// 2026-12-08 실측: 목록에 models/gemini-3.5-live-translate-preview 와 models/gemini-4-live-translate
// 두 개가 나온다(둘 다 inputTokenLimit 16384, bidiGenerateContent).

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cross-livetranslate/internal/config"
)

const (
	modelsURL = "https://generativelanguage.googleapis.com/v1beta/models?pageSize=1000"
	modelsTTL = 1 * time.Hour
)

// ModelEntry 는 설정 창에 보여 줄 번역 모델 하나다. ID 는 setup 에 그대로 넣는 "models/..." 형태다.
type ModelEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

var translateVersionRe = regexp.MustCompile(`^models/gemini-(\d+(?:\.\d+)?)-`)

// translateVersion returns the numeric version in "models/gemini-<ver>-...", -1 otherwise.
func translateVersion(id string) float64 {
	m := translateVersionRe.FindStringSubmatch(id)
	if m == nil {
		return -1
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return -1
	}
	return v
}

func isPreview(id string) bool {
	return strings.Contains(id, "preview") || strings.Contains(id, "-exp")
}

type modelsResponse struct {
	Models []struct {
		Name                       string   `json:"name"`
		DisplayName                string   `json:"displayName"`
		SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
	} `json:"models"`
}

// parseTranslateModels keeps Live API translate models, newest first.
func parseTranslateModels(body []byte) ([]ModelEntry, error) {
	var r modelsResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("gemini: 모델 목록 해석 실패: %w", err)
	}
	var out []ModelEntry
	for _, m := range r.Models {
		id := strings.TrimSpace(m.Name)
		if id == "" || !strings.Contains(id, "live-translate") {
			continue
		}
		bidi := false
		for _, g := range m.SupportedGenerationMethods {
			if g == "bidiGenerateContent" {
				bidi = true
				break
			}
		}
		if !bidi {
			continue
		}
		if !strings.HasPrefix(id, "models/") {
			id = "models/" + id
		}
		name := strings.TrimSpace(m.DisplayName)
		if name == "" {
			name = strings.TrimPrefix(id, "models/")
		}
		out = append(out, ModelEntry{ID: id, Name: name})
	}
	sort.SliceStable(out, func(i, j int) bool {
		vi, vj := translateVersion(out[i].ID), translateVersion(out[j].ID)
		if vi != vj {
			return vi > vj
		}
		pi, pj := isPreview(out[i].ID), isPreview(out[j].ID)
		if pi != pj {
			return !pi
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// NormalizeModelID adds the "models/" prefix when missing (빈 값은 그대로).
func NormalizeModelID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, "models/") {
		return id
	}
	return "models/" + id
}

// LatestModel returns the newest model in a list sorted by parseTranslateModels.
// 목록이 비면 config.GeminiModel.
func LatestModel(models []ModelEntry) string {
	if len(models) == 0 {
		return config.GeminiModel
	}
	return models[0].ID
}

var cache struct {
	sync.Mutex
	keyHash string
	at      time.Time
	models  []ModelEntry
}

func keyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return string(sum[:8])
}

// FetchTranslateModels returns the Live translate models available to this key, newest first.
// 같은 키로 modelsTTL 안에 다시 부르면 저장해 둔 목록을 돌려준다. 키는 header 에만 싣는다.
func FetchTranslateModels(ctx context.Context, key string) ([]ModelEntry, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("gemini: API 키가 없습니다")
	}
	h := keyHash(key)
	cache.Lock()
	if cache.keyHash == h && time.Since(cache.at) < modelsTTL && len(cache.models) > 0 {
		out := append([]ModelEntry(nil), cache.models...)
		cache.Unlock()
		return out, nil
	}
	cache.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-goog-api-key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini: 모델 목록 요청 실패: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gemini: 모델 목록 응답 %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("gemini: 모델 목록 읽기 실패: %w", err)
	}
	models, err := parseTranslateModels(body)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("gemini: 번역 모델이 목록에 없습니다")
	}
	cache.Lock()
	cache.keyHash, cache.at, cache.models = h, time.Now(), append([]ModelEntry(nil), models...)
	cache.Unlock()
	return models, nil
}

// ResolveModel decides the model to connect with.
//
//	pinned == ""             → 목록의 최신 모델(목록 실패 시 config.GeminiModel)
//	pinned 가 목록에 있음     → pinned
//	pinned 가 목록에 없음     → 최신 모델(폐지된 모델로 연결이 실패하지 않게)
//	목록 실패 + pinned 있음   → pinned
func ResolveModel(ctx context.Context, key, pinned string) (model, note string) {
	pinned = NormalizeModelID(pinned)
	models, err := FetchTranslateModels(ctx, key)
	if err != nil {
		if pinned != "" {
			return pinned, fmt.Sprintf("선택한 모델 사용(목록 확인 실패: %v)", err)
		}
		return config.GeminiModel, fmt.Sprintf("기본 모델 사용(목록 확인 실패: %v)", err)
	}
	latest := LatestModel(models)
	if pinned == "" {
		return latest, "자동 선택(최신)"
	}
	for _, m := range models {
		if m.ID == pinned {
			return pinned, "선택한 모델 사용"
		}
	}
	return latest, fmt.Sprintf("선택한 모델 %q 이 목록에 없어 최신 모델로 대체", pinned)
}
