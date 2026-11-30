// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

package server

// videosora_test.go /v1/video/generations + GET /v1/videos/{id}(/content)：Sora 兼容入口的
// 提交形状转换（seconds 字符串、size 折算 aspect_ratio、input_reference 首帧）、
// 任务归属反查（无 uid 的轮询/下载）、成片代理下载、完成记账与去重。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yreidev/workbuddy2api-panel/internal/auth"
	"github.com/yreidev/workbuddy2api-panel/internal/upstream"
	"github.com/yreidev/workbuddy2api-panel/internal/usage"
)

// soraRig 假上游：视频两路径（同 videoRig）+ COS 直链下载路径。
type soraRig struct {
	mu         sync.Mutex
	genCalls   []string
	taskTokens []string
	downloads  []string
}

const videoCOSBody = "\x00\x00\x00\x18ftypmp42fakevideo"

const soraTaskDone = `{"code":0,"msg":"ok","data":{"id":"1312831544-minimax_video_h3-49ea82e0","status":"completed",
"created_at":1730000000,"completed_at":1730000100,
"data":[{"url":"https://cos.example/v1.mp4"}],
"usage":{"output_video_duration":4,"output_video_tokens":200000,"credit":68}}}`

func (s *soraRig) client() *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			s.mu.Lock()
			defer s.mu.Unlock()
			switch {
			case r.URL.Path == "/v2/videos/generations":
				s.genCalls = append(s.genCalls, tok)
				return textResp(200, "application/json", videoGenOK), nil
			case r.URL.Path == "/v2/videos/tasks":
				s.taskTokens = append(s.taskTokens, tok)
				return textResp(200, "application/json", soraTaskDone), nil
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, ".mp4"):
				s.downloads = append(s.downloads, r.URL.String())
				return textResp(200, "video/mp4", videoCOSBody), nil
			}
			return textResp(404, "application/json", `{"code":404}`), nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
}

// newSoraHandler 单号池 + Sora 假上游。
func newSoraHandler(t *testing.T, rig *soraRig) (*Handler, *usage.Recorder) {
	t.Helper()
	old := rotateBackoffBase
	rotateBackoffBase = 0
	t.Cleanup(func() { rotateBackoffBase = old })
	p := testPoolWith(
		&auth.Auth{UID: "a", Nickname: "甲", AccessToken: "at-a", ExpiresAt: 9999999999},
	)
	rec := usage.New("")
	h := NewHandler(Config{Pool: p, Upstream: rig.client(), SoftCooldown: time.Minute, Usage: rec})
	return h, rec
}

// TestSoraGenerateSubmit 提交：Sora 形状体（seconds 字符串、size、input_reference）被
// 接收并转成上游体；响应只带 {id, model, status}（ClipForge 只认 response.id）。
func TestSoraGenerateSubmit(t *testing.T) {
	rig := &soraRig{}
	h, _ := newSoraHandler(t, rig)
	r := post(h, "/v1/video/generations",
		`{"model":"minimax-video-h3","prompt":"海浪慢镜头","seconds":"4","size":"720x1280","input_reference":"https://img.example/first.png"}`)
	if r.Code != 200 {
		t.Fatalf("code=%d body=%s", r.Code, r.Body)
	}
	var out struct {
		ID     string `json:"id"`
		Model  string `json:"model"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.ID != "1312831544-minimax_video_h3-49ea82e0" || out.Model != "minimax-video-h3" || out.Status != "queued" {
		t.Fatalf("提交响应 = %s", r.Body)
	}
	if gens := rig.genCalls; len(gens) != 1 || gens[0] != "at-a" {
		t.Errorf("generations 令牌 = %v", gens)
	}
}

// TestSoraTaskPollAndContent 轮询与下载：不带 uid 的 GET 按提交时记的归属反查账号；
// completed 回 status+seconds；content 代理下载 COS 直链回 video/mp4，不 302。
func TestSoraTaskPollAndContent(t *testing.T) {
	rig := &soraRig{}
	h, rec := newSoraHandler(t, rig)
	if r := post(h, "/v1/video/generations", `{"model":"minimax-video-h3","prompt":"p","seconds":"4"}`); r.Code != 200 {
		t.Fatalf("提交失败 code=%d body=%s", r.Code, r.Body)
	}
	taskID := "1312831544-minimax_video_h3-49ea82e0"

	// 轮询：不带 uid。
	req := httptest.NewRequest("GET", "/v1/videos/"+taskID, nil)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req)
	if rec1.Code != 200 {
		t.Fatalf("轮询 code=%d body=%s", rec1.Code, rec1.Body)
	}
	var st struct {
		ID      string `json:"id"`
		Status  string `json:"status"`
		Model   string `json:"model"`
		Seconds string `json:"seconds"`
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.ID != taskID || st.Status != "completed" || st.Model != "minimax-video-h3" || st.Seconds != "4" {
		t.Fatalf("轮询响应 = %s", rec1.Body)
	}
	if toks := rig.taskTokens; len(toks) != 1 || toks[0] != "at-a" {
		t.Errorf("tasks 令牌 = %v", toks)
	}

	// 成片下载：代理流回，不重定向。
	req2 := httptest.NewRequest("GET", "/v1/videos/"+taskID+"/content", nil)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("下载 code=%d body=%s", rec2.Code, rec2.Body)
	}
	if ct := rec2.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("Content-Type = %s", ct)
	}
	if body := rec2.Body.String(); !strings.Contains(body, "ftypmp42") {
		t.Errorf("下载内容不含 mp4 数据：%q", body[:min(len(body), 32)])
	}
	if dl := rig.downloads; len(dl) != 1 || dl[0] != "https://cos.example/v1.mp4" {
		t.Errorf("代理下载 URL = %v", dl)
	}

	// 完成记账只记一次（多轮轮询去重）。
	u := rec.Snapshot(24, nil)
	var credit float64
	for _, m := range u.CreditByModel {
		if m.Key == "minimax-video-h3" {
			credit = m.Credits
		}
	}
	if credit != 68 {
		t.Errorf("CreditByModel = %v，应 68", credit)
	}
}

// TestSoraTaskUnknown 未知任务（无归属且池里不是单号）回 404 task_not_found。
func TestSoraTaskUnknown(t *testing.T) {
	rig := &soraRig{}
	// 未知任务：双号池无归属 → videoTaskAccount("") 拿不到唯一号 → 404 task_not_found。
	old := rotateBackoffBase
	rotateBackoffBase = 0
	t.Cleanup(func() { rotateBackoffBase = old })
	p := testPoolWith(
		&auth.Auth{UID: "a", Nickname: "甲", AccessToken: "at-a", ExpiresAt: 9999999999},
		&auth.Auth{UID: "b", Nickname: "乙", AccessToken: "at-b", ExpiresAt: 9999999999},
	)
	h2 := NewHandler(Config{Pool: p, Upstream: rig.client(), SoftCooldown: time.Minute})
	req := httptest.NewRequest("GET", "/v1/videos/unknown-task", nil)
	rec1 := httptest.NewRecorder()
	h2.ServeHTTP(rec1, req)
	if rec1.Code != 404 {
		t.Fatalf("未知任务应 404，code=%d body=%s", rec1.Code, rec1.Body)
	}
}

// TestSoraSizeToAspect size 折算画幅比。
func TestSoraSizeToAspect(t *testing.T) {
	cases := map[string]string{
		"720x1280":  "9:16",
		"1280x720":  "16:9",
		"768x1344":  "9:16",
		"1024x1024": "1:1",
		"garbage":   "",
		"":          "",
		"x":         "",
	}
	for in, want := range cases {
		if got := videoSizeToAspect(in); got != want {
			t.Errorf("videoSizeToAspect(%q) = %q, want %q", in, got, want)
		}
	}
}
