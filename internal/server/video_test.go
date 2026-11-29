// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

package server

// video_test.go /v1/videos/generations 与 /v1/videos/tasks：提交选号与换号、必填校验、
// 任务的查询绑定提交账号、完成时的用量记账。

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yreidev/workbuddy2api-panel/internal/auth"
	"github.com/yreidev/workbuddy2api-panel/internal/pool"
	"github.com/yreidev/workbuddy2api-panel/internal/upstream"
	"github.com/yreidev/workbuddy2api-panel/internal/usage"
)

// videoRig 假上游：只接 /v2/videos/generations 与 /v2/videos/tasks，按路径回固定内容，别的路径 404。
type videoRig struct {
	mu         sync.Mutex
	genCalls   []string // generations 收到的 Authorization 令牌（按顺序）
	taskTokens []string // tasks 收到的令牌
	genStatus  int      // generations 回的状态码（默认 200）
}

const videoGenOK = `{"code":0,"msg":"ok","data":{"id":"1312831544-minimax_video_h3-49ea82e0"}}`
const videoTaskDone = `{"code":0,"msg":"ok","data":{"id":"1312831544-minimax_video_h3-49ea82e0","status":"completed",
"created_at":1730000000,"completed_at":1730000100,
"data":[{"url":"https://cos.example/v1.mp4"}],
"usage":{"output_video_duration":4,"output_video_tokens":200000,"credit":68}}}`

func (v *videoRig) client() *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			v.mu.Lock()
			defer v.mu.Unlock()
			switch r.URL.Path {
			case "/v2/videos/generations":
				v.genCalls = append(v.genCalls, tok)
				if v.genStatus != 0 {
					return textResp(v.genStatus, "application/json", `{"code":14018,"msg":"insufficient credit"}`), nil
				}
				return textResp(200, "application/json", videoGenOK), nil
			case "/v2/videos/tasks":
				v.taskTokens = append(v.taskTokens, tok)
				return textResp(200, "application/json", videoTaskDone), nil
			}
			return textResp(404, "application/json", `{"code":404}`), nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
}

func (v *videoRig) gens() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.genCalls...)
}

func (v *videoRig) tasks() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.taskTokens...)
}

// newVideoHandler 两号池（甲积分高先被选中）+ 视频假上游 + 用量记账开着。
func newVideoHandler(t *testing.T, rig *videoRig) (*Handler, *pool.Pool, *usage.Recorder) {
	t.Helper()
	old := rotateBackoffBase
	rotateBackoffBase = 0
	t.Cleanup(func() { rotateBackoffBase = old })
	p := testPoolWith(
		&auth.Auth{UID: "a", Nickname: "甲", AccessToken: "at-a", ExpiresAt: 9999999999},
		&auth.Auth{UID: "b", Nickname: "乙", AccessToken: "at-b", ExpiresAt: 9999999999},
	)
	p.SetCredits("a", 2000, 0)
	rec := usage.New("")
	h := NewHandler(Config{Pool: p, Upstream: rig.client(), SoftCooldown: time.Minute, Usage: rec})
	return h, p, rec
}

// TestVideoGenerateHappyPath 提交：选中的号发 generations；回应带 task_id/uid/nickname；
// 查询用同一号发 tasks；两号池不带 uid 的查询被拒；完成时积分记进用量。
func TestVideoGenerateHappyPath(t *testing.T) {
	rig := &videoRig{}
	h, _, rec := newVideoHandler(t, rig)
	r := post(h, "/v1/videos/generations", `{"model":"minimax-video-h3","prompt":"一段海浪拍打礁石的慢镜头","seconds":4}`)
	if r.Code != 200 {
		t.Fatalf("code=%d body=%s", r.Code, r.Body)
	}
	var out struct {
		TaskID   string `json:"task_id"`
		UID      string `json:"uid"`
		Nickname string `json:"nickname"`
		Model    string `json:"model"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.TaskID != "1312831544-minimax_video_h3-49ea82e0" || out.UID != "a" || out.Nickname != "甲" || out.Model != "minimax-video-h3" || out.Status != "queued" {
		t.Fatalf("提交回应 = %s", r.Body)
	}
	if gens := rig.gens(); len(gens) != 1 || gens[0] != "at-a" {
		t.Errorf("generations 令牌 = %v", gens)
	}

	// 两号池不带 uid 的查询应 400（任务绑提交账号，不知道用哪个号查）。
	if qr := post(h, "/v1/videos/tasks", `{"task_id":"1312831544-minimax_video_h3-49ea82e0"}`); qr.Code != 400 {
		t.Fatalf("两号池不带 uid 应 400，code=%d body=%s", qr.Code, qr.Body)
	}
	qr := post(h, "/v1/videos/tasks", `{"task_id":"1312831544-minimax_video_h3-49ea82e0","uid":"a","model":"minimax-video-h3"}`)
	if qr.Code != 200 {
		t.Fatalf("code=%d body=%s", qr.Code, qr.Body)
	}
	var task struct {
		Status string `json:"status"`
		Usage  struct {
			Credit float64 `json:"credit"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(qr.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	if task.Status != "completed" || task.Usage.Credit != 68 {
		t.Fatalf("查询回应 = %s", qr.Body)
	}
	if toks := rig.tasks(); len(toks) != 1 || toks[0] != "at-a" {
		t.Errorf("tasks 令牌 = %v", toks)
	}
	// 记账：完成的那次查询把 68 积分记到 minimax-video-h3。
	u := rec.Snapshot(24, nil)
	var credit float64
	for _, m := range u.CreditByModel {
		if m.Key == "minimax-video-h3" {
			credit = m.Credits
		}
	}
	if credit != 68 {
		t.Errorf("CreditByModel minimax-video-h3 = %v，应 68", credit)
	}
}

// TestVideoGenerateValidation model/prompt 缺失直接 400，不选号不打上游。
func TestVideoGenerateValidation(t *testing.T) {
	rig := &videoRig{}
	h, _, _ := newVideoHandler(t, rig)
	for name, body := range map[string]string{
		"缺 model":  `{"prompt":"p"}`,
		"缺 prompt": `{"model":"minimax-video-h3"}`,
	} {
		if r := post(h, "/v1/videos/generations", body); r.Code != 400 {
			t.Errorf("%s：应 400，code=%d body=%s", name, r.Code, r.Body)
		}
	}
	if gens := rig.gens(); len(gens) != 0 {
		t.Errorf("校验失败不应打上游，gens=%v", gens)
	}
}

// TestVideoTaskUsageDedup 同一 completed 任务多轮轮询只记一次账（task_id 去重）。
func TestVideoTaskUsageDedup(t *testing.T) {
	rig := &videoRig{}
	h, _, rec := newVideoHandler(t, rig)
	for i := 0; i < 3; i++ {
		qr := post(h, "/v1/videos/tasks", `{"task_id":"1312831544-minimax_video_h3-49ea82e0","uid":"a","model":"minimax-video-h3"}`)
		if qr.Code != 200 {
			t.Fatalf("第 %d 次查询应 200，code=%d body=%s", i, qr.Code, qr.Body)
		}
	}
	u := rec.Snapshot(24, nil)
	var credit float64
	for _, m := range u.CreditByModel {
		if m.Key == "minimax-video-h3" {
			credit = m.Credits
		}
	}
	if credit != 68 {
		t.Errorf("三轮轮询只应记一次 68，got %v", credit)
	}
}

// TestVideoGenerateRotation 余额不足罚号换号：甲乙都 402 → 换完全部号后按 no_healthy_account 口径回错，
// 两个号都被罚入冷却。
func TestVideoGenerateRotation(t *testing.T) {
	rig := &videoRig{genStatus: 402}
	h, p, _ := newVideoHandler(t, rig)
	r := post(h, "/v1/videos/generations", `{"model":"minimax-video-h3","prompt":"p"}`)
	if r.Code == 200 {
		t.Fatalf("全 402 不应成功：%s", r.Body)
	}
	if gens := rig.gens(); len(gens) != 2 {
		t.Errorf("应换过两个号，gens=%v", gens)
	}
	for _, uid := range []string{"a", "b"} {
		st, _ := p.Status(uid)
		if !st.Cooling {
			t.Errorf("号 %s 应被罚入冷却：%+v", uid, st)
		}
	}
}
