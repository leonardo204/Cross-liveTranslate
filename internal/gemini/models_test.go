package gemini

import "testing"

// 2026-12-08 실제 응답을 줄인 것: 일반 Live 대화 모델과 bidi 미지원 모델이 섞여 있다.
const sampleModels = `{"models":[
 {"name":"models/gemini-3.5-live-translate-preview","displayName":"Gemini 3.5 Live Translate Preview","supportedGenerationMethods":["bidiGenerateContent"]},
 {"name":"models/gemini-4-live","displayName":"Gemini 4 Live","supportedGenerationMethods":["bidiGenerateContent"]},
 {"name":"models/gemini-4-live-translate","displayName":"Gemini 4 Live Translate","supportedGenerationMethods":["bidiGenerateContent"]},
 {"name":"models/gemini-4-live-translate-preview","displayName":"Gemini 4 Live Translate Preview","supportedGenerationMethods":["bidiGenerateContent"]},
 {"name":"models/gemini-9-live-translate-docs","displayName":"x","supportedGenerationMethods":["generateContent"]},
 {"name":"models/gemini-3.6-flash","displayName":"Gemini 3.6 Flash","supportedGenerationMethods":["generateContent"]}
]}`

func TestParseTranslateModels(t *testing.T) {
	got, err := parseTranslateModels([]byte(sampleModels))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"models/gemini-4-live-translate",
		"models/gemini-4-live-translate-preview",
		"models/gemini-3.5-live-translate-preview",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d models: %+v", len(got), got)
	}
	for i, w := range want {
		if got[i].ID != w {
			t.Errorf("[%d] = %s, want %s", i, got[i].ID, w)
		}
	}
	if LatestModel(got) != "models/gemini-4-live-translate" {
		t.Errorf("latest = %s", LatestModel(got))
	}
	if got[0].Name != "Gemini 4 Live Translate" {
		t.Errorf("name = %q", got[0].Name)
	}
}

func TestNormalizeModelID(t *testing.T) {
	cases := map[string]string{
		"":                                 "",
		"gemini-4-live-translate":          "models/gemini-4-live-translate",
		" models/gemini-4-live-translate ": "models/gemini-4-live-translate",
	}
	for in, w := range cases {
		if g := NormalizeModelID(in); g != w {
			t.Errorf("NormalizeModelID(%q) = %q, want %q", in, g, w)
		}
	}
}
