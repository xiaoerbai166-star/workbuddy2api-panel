// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

// videosora.go OpenAI Sora 风格的视频兼容入口，给只认 OpenAI 视频契约的客户端（如
// ClipForge 的 OpenAIProvider legacy 路径）直连本网关用，三个路由：
//   - POST /v1/video/generations：提交，体 {model, prompt, seconds?, size?, input_reference?}，
//     回 {id, model, status:"queued"}（客户端只认 response.id）。
//   - GET /v1/videos/{id}：轮询，回 {id, status, model?, seconds?, error?}；状态枚举沿用上游
//     （queued/in_progress/completed/failed，均在 ClipForge 的映射表里）。
//   - GET /v1/videos/{id}/content：成片下载，网关代理 COS 直回流（不能 302：ClipForge 下载
//     用 redirect:"error"）。
//
// 与 /v1/videos/* 两入口的关系：同一套提交/查询/记账（runVideoGenerate、VideoTask、
// noteVideoUsage），只是请求/响应形状翻成 Sora 兼容契约。Sora 契约没有 uid 字段，
// 提交账号的绑定关系存进程内 videoOwners（task_id → uid+model）；进程重启后集合清空，
// 单号池仍可用（videoTaskAccount 的单号回退），多号池重启后查旧任务需等客户端重新提交。
// size "WxH" 折算 aspect_ratio 放进 extra_parameters（上游按 aspect_ratio 出画幅）。

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yreidev/workbuddy2api-panel/internal/upstream"
)

// videoDownloadTimeout 成片代理下载的上限（客户端侧下载超时 120s，网关侧同量级）。
const videoDownloadTimeout = 120 * time.Second

// videoDownloadClient 兜底下载 client（Client.HTTP 缺省时用，测试可注入 Upstream.HTTP）。
var videoDownloadClient = &http.Client{Timeout: videoDownloadTimeout}

// soraGenerateBody POST /v1/video/generations 的请求体（OpenAI Sora 兼容形状）。
// seconds 是字符串（ClipForge 传 String(duration)）；size 形如 "720x1280"；
// input_reference 是首帧图 URL。
type soraGenerateBody struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	Seconds        string `json:"seconds,omitempty"`
	Size           string `json:"size,omitempty"`
	InputReference string `json:"input_reference,omitempty"`
}

// videoOwner Sora 入口的任务归属：提交时记下提交账号与模型名，轮询/下载/记账都用它。
type videoOwner struct {
	uid   string
	model string
}

// videoSoraGenerations POST /v1/video/generations：Sora 兼容提交。
func (h *Handler) videoSoraGenerations(w http.ResponseWriter, r *http.Request) {
	body, err := readRequestBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var req soraGenerateBody
	if err := json.Unmarshal(body, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "request body is not valid JSON: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Model) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "model is required")
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "prompt is required")
		return
	}
	_, bare := resolveModel(req.Model)
	p := principalFrom(r.Context())
	if d := h.keyDenial(p, bare, time.Now()); d != nil {
		denialHeaders(w, d)
		writeOpenAIError(w, d.Status, d.Code, d.Message)
		return
	}
	out := h.runVideoGenerate(r, soraToVideoBody(req), bare)
	if out.err != nil {
		writeOpenAIError(w, out.status, out.code, out.err.Error())
		return
	}
	h.videoNoteOwner(out.taskID, out.uid, bare)
	writeJSON(w, http.StatusOK, map[string]any{
		"id":     out.taskID,
		"model":  bare,
		"status": "queued",
	})
}

// soraToVideoBody Sora 兼容体翻成内部视频提交体：seconds 字符串转整数；size 折算
// aspect_ratio 进 extra_parameters；input_reference 即首帧图。
func soraToVideoBody(req soraGenerateBody) videoGenerateBody {
	out := videoGenerateBody{
		Model:    req.Model,
		Prompt:   req.Prompt,
		ImageURL: strings.TrimSpace(req.InputReference),
	}
	if s := strings.TrimSpace(req.Seconds); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			out.Seconds = n
		}
	}
	if ar := videoSizeToAspect(req.Size); ar != "" {
		out.Extra = map[string]any{"aspect_ratio": ar}
	}
	return out
}

// videoSizeToAspect "720x1280" 折算最近的常用画幅比（对数距离最小）；解析不了返回空。
func videoSizeToAspect(size string) string {
	parts := strings.SplitN(strings.ToLower(strings.TrimSpace(size)), "x", 2)
	if len(parts) != 2 {
		return ""
	}
	w, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return ""
	}
	candidates := [][2]int{{9, 16}, {16, 9}, {1, 1}, {3, 4}, {4, 3}, {9, 21}, {21, 9}, {2, 3}, {3, 2}, {4, 5}, {5, 4}}
	best, bestDiff := "", math.MaxFloat64
	target := math.Log(float64(w) / float64(h))
	for _, c := range candidates {
		d := math.Abs(target - math.Log(float64(c[0])/float64(c[1])))
		if d < bestDiff {
			bestDiff, best = d, fmt.Sprintf("%d:%d", c[0], c[1])
		}
	}
	return best
}

// videoSoraTask GET /v1/videos/{id}：Sora 兼容轮询。状态沿用上游枚举（ClipForge 映射表
// 认 queued/pending/in_progress/processing/completed/failed/cancelled）；完成时记账。
func (h *Handler) videoSoraTask(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if strings.TrimSpace(taskID) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "task id is required")
		return
	}
	owner, _ := h.videoOwnerOf(taskID)
	acct := h.videoTaskAccount(owner.uid)
	if acct == nil {
		writeOpenAIError(w, http.StatusNotFound, "task_not_found",
			"unknown task or its account is unavailable; resubmit the video generation")
		return
	}
	if acct.NeedsRefresh(h.cfg.RefreshSkew) {
		if err := h.cfg.Upstream.RefreshToken(acct); err != nil {
			writeOpenAIError(w, http.StatusBadGateway, "upstream_error", "refresh token: "+err.Error())
			return
		}
		_ = acct.SaveAtomic()
	}
	st, err := h.cfg.Upstream.VideoTask(r.Context(), acct, taskID)
	if err != nil {
		var ue *upstream.Error
		if errors.As(err, &ue) {
			writeOpenAIError(w, ue.Status, "video_task_failed", ue.Msg)
			return
		}
		writeOpenAIError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	if st.Status == "completed" && st.Usage != nil && st.Usage.Credit > 0 {
		h.noteVideoUsage(acct, owner.model, st)
	}
	resp := map[string]any{
		"id":     st.ID,
		"status": st.Status,
	}
	if owner.model != "" {
		resp["model"] = owner.model
	}
	if st.Status == "failed" {
		resp["error"] = map[string]any{"message": "video generation failed", "code": "video_failed"}
	}
	if st.Status == "completed" && st.Usage != nil && st.Usage.OutputVideoDuration > 0 {
		resp["seconds"] = strconv.FormatInt(st.Usage.OutputVideoDuration, 10)
	}
	writeJSON(w, http.StatusOK, resp)
}

// videoSoraContent GET /v1/videos/{id}/content：Sora 兼容成片下载。网关侧把 COS 签名直链
// 拉回来再流式转给客户端（客户端的下载不吃重定向，不能回 302）。
func (h *Handler) videoSoraContent(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if strings.TrimSpace(taskID) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "task id is required")
		return
	}
	owner, _ := h.videoOwnerOf(taskID)
	acct := h.videoTaskAccount(owner.uid)
	if acct == nil {
		writeOpenAIError(w, http.StatusNotFound, "task_not_found",
			"unknown task or its account is unavailable; resubmit the video generation")
		return
	}
	if acct.NeedsRefresh(h.cfg.RefreshSkew) {
		if err := h.cfg.Upstream.RefreshToken(acct); err != nil {
			writeOpenAIError(w, http.StatusBadGateway, "upstream_error", "refresh token: "+err.Error())
			return
		}
		_ = acct.SaveAtomic()
	}
	st, err := h.cfg.Upstream.VideoTask(r.Context(), acct, taskID)
	if err != nil {
		var ue *upstream.Error
		if errors.As(err, &ue) {
			writeOpenAIError(w, ue.Status, "video_task_failed", ue.Msg)
			return
		}
		writeOpenAIError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	if st.Status != "completed" || len(st.Videos) == 0 || strings.TrimSpace(st.Videos[0].URL) == "" {
		writeOpenAIError(w, http.StatusNotFound, "video_not_ready",
			"task is "+st.Status+" or has no output video yet")
		return
	}
	h.streamRemoteVideo(w, r, st.Videos[0].URL)
}

// streamRemoteVideo 把远端成片（COS 签名直链，无需鉴权头）原样流回客户端。
func (h *Handler) streamRemoteVideo(w http.ResponseWriter, r *http.Request, url string) {
	ctx, cancel := context.WithTimeout(r.Context(), videoDownloadTimeout)
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "download_failed", "build request: "+err.Error())
		return
	}
	hc := h.cfg.Upstream.HTTP
	if hc == nil {
		hc = videoDownloadClient
	}
	resp, err := hc.Do(hreq)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "download_failed", "fetch video: "+err.Error())
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		writeOpenAIError(w, http.StatusBadGateway, "download_failed",
			"video source returned "+strconv.Itoa(resp.StatusCode))
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	if resp.ContentLength > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, resp.Body)
}

// videoNoteOwner 记 Sora 入口的任务归属（task_id → uid+model），轮询/下载/记账反查用。
func (h *Handler) videoNoteOwner(taskID, uid, model string) {
	h.videoMu.Lock()
	defer h.videoMu.Unlock()
	if h.videoOwners == nil {
		h.videoOwners = make(map[string]videoOwner)
	}
	h.videoOwners[taskID] = videoOwner{uid: uid, model: model}
}

// videoOwnerOf 反查任务归属。
func (h *Handler) videoOwnerOf(taskID string) (videoOwner, bool) {
	h.videoMu.Lock()
	defer h.videoMu.Unlock()
	o, ok := h.videoOwners[taskID]
	return o, ok
}
