// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

// video.go 视频生成入口。上游接口见 upstream/video.go，对外两个入口：
//   - POST /v1/videos/generations：提交生成任务，回 {task_id, uid, nickname, status}。
//   - POST /v1/videos/tasks：按 task_id 查询，回上游状态原样（成片链接、积分用量）。
//
// 选号、在途名额、刷新令牌、罚号/换号与对话同一套（runVideoGenerate，参考 runSearch）；视频任务的
// 生成是异步的，查询不换号——任务在上游已绑定提交时的账号，换号查不到（14410 task not found）。
// 查询按客户端提供的 uid 直取该号（提交响应里带 uid）；单号池（如 7866 测试实例）可省略 uid。
// 计费记账：任务完成的那次查询把 usage.credit 记进用量与积分（Usage.Add + RecordTokenUsage）。
//
// 视频模型不在 /v1/models 列表里（client.go nonChatModel 剔除），白名单按裸模型名校验。

package server

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/yreidev/workbuddy2api-panel/internal/auth"
	"github.com/yreidev/workbuddy2api-panel/internal/logfmt"
	"github.com/yreidev/workbuddy2api-panel/internal/pool"
	"github.com/yreidev/workbuddy2api-panel/internal/upstream"
	"github.com/yreidev/workbuddy2api-panel/internal/usage"
)

// videoGenerateBody POST /v1/videos/generations 的请求体。
type videoGenerateBody struct {
	Model           string                    `json:"model"`
	Prompt          string                    `json:"prompt"`
	Seconds         int                       `json:"seconds,omitempty"`
	ImageURL        string                    `json:"image_url,omitempty"`
	LastImageURL    string                    `json:"last_image_url,omitempty"`
	ReferenceImages []upstream.VideoReference `json:"reference_images,omitempty"`
	ReferenceVideos []upstream.VideoReference `json:"reference_videos,omitempty"`
	ReferenceAudios []upstream.VideoReference `json:"reference_audios,omitempty"`
	Extra           map[string]any            `json:"extra_parameters,omitempty"`
	// Watermark 官方客户端硬编码 true；默认 true，显式传 false 才关。
	Watermark *bool `json:"watermark,omitempty"`
}

// videoTaskBody POST /v1/videos/tasks 的请求体。uid 可选：多号池时指定提交用的账号；
// model 可选：完成记账用（缺省记 "(video)"）。
type videoTaskBody struct {
	TaskID string `json:"task_id"`
	UID    string `json:"uid,omitempty"`
	Model  string `json:"model,omitempty"`
}

// videoGenerations POST /v1/videos/generations。
func (h *Handler) videoGenerations(w http.ResponseWriter, r *http.Request) {
	body, err := readRequestBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var req videoGenerateBody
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
	out := h.runVideoGenerate(r, req, bare)
	if out.err != nil {
		writeOpenAIError(w, out.status, out.code, out.err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task_id":    out.taskID,
		"uid":        out.uid,
		"nickname":   out.nick,
		"model":      bare,
		"status":     "queued",
		"created_at": time.Now().Unix(),
	})
}

// runVideoGenerate 换着号提交一次视频生成任务（规则同 runSearch：选号→在途→刷新→提交→释放；
// 罚号口径同 searchPenalized）。生成是异步的，提交成功即返回，不等奖。
func (h *Handler) runVideoGenerate(r *http.Request, req videoGenerateBody, bare string) videoOut {
	ctx := r.Context()
	tried, _ := h.keyScope(ctx)
	var lastErr error
	var slot slotWait
	for i := 0; i < h.cfg.MaxRotate; i++ {
		freed := h.cfg.Pool.SlotFreed()
		acct := h.cfg.Pool.PickExcludingForRealm(tried, "", "cn")
		if acct == nil && h.waitSlot(ctx, freed, &slot, tried, "", "cn") {
			i--
			continue
		}
		if acct == nil {
			break
		}
		tried[acct.UID] = true
		woke := slot.woke
		slot.woke = false
		if !acquireInFlight(h.cfg.Pool, acct.UID) {
			if woke {
				delete(tried, acct.UID)
				i--
				continue
			}
			if !rotateBackoff(i, ctx) {
				break
			}
			continue
		}
		if acct.NeedsRefresh(h.cfg.RefreshSkew) {
			if err := h.cfg.Upstream.RefreshToken(acct); err != nil {
				h.cfg.Pool.Release(acct.UID)
				lastErr = err
				var ue *upstream.Error
				if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
					h.cfg.Pool.Disable(acct.UID, "refresh session dead")
				} else if !upstream.IsRouteError(err) {
					h.cfg.Pool.NoteError(acct.UID)
				}
				if !rotateBackoff(i, ctx) {
					break
				}
				continue
			}
			if err := acct.SaveAtomic(); err != nil {
				log.Printf("ERR: [server] video refresh acct=%s: save auth failed: %v", logfmt.Label(acct.UID, acct.Nickname), err)
			}
		}
		taskID, err := h.cfg.Upstream.VideoGenerate(ctx, acct, h.videoUpstreamRequest(req))
		h.cfg.Pool.Release(acct.UID)
		if err == nil {
			return videoOut{taskID: taskID, uid: acct.UID, nick: acct.Nickname}
		}
		lastErr = err
		if ctx.Err() != nil {
			break // 客户端走了：不换号，也不罚号
		}
		var ue *upstream.Error
		if upstream.IsRouteError(err) {
			if !rotateBackoff(i, ctx) {
				break
			}
			continue
		}
		if errors.As(err, &ue) && videoPenalized(ue.Kind) {
			h.applyErrorPolicy(acct.UID, ue.Kind, ue.Msg, "", ue)
		}
		// 其余错误说明不了号有问题：不罚号，只换号。
		if !rotateBackoff(i, ctx) {
			break
		}
	}
	return h.videoGaveUp(lastErr, &slot)
}

// videoUpstreamRequest 组装上游请求体（watermark 默认 true，同官方客户端）。
func (h *Handler) videoUpstreamRequest(req videoGenerateBody) upstream.VideoRequest {
	wm := true
	if req.Watermark != nil {
		wm = *req.Watermark
	}
	_, bare := resolveModel(req.Model)
	return upstream.VideoRequest{
		Model:           bare,
		Prompt:          req.Prompt,
		Watermark:       wm,
		Seconds:         req.Seconds,
		ImageURL:        req.ImageURL,
		LastImageURL:    req.LastImageURL,
		ReferenceImages: req.ReferenceImages,
		ReferenceVideos: req.ReferenceVideos,
		ReferenceAudios: req.ReferenceAudios,
		Extra:           req.Extra,
	}
}

// videoPenalized 视频失败里说明号本身有状况的几类，口径同 searchPenalized。
func videoPenalized(kind upstream.ErrKind) bool {
	switch kind {
	case upstream.ErrHardCredit, upstream.ErrSoftRate, upstream.ErrSessionDead, upstream.ErrAccountFault, upstream.ErrWafBlock:
		return true
	}
	return false
}

// videoGaveUp 不能再换号时的末端错误，口径同 searchGaveUp 的主干。
func (h *Handler) videoGaveUp(lastErr error, slot *slotWait) videoOut {
	out := videoOut{status: http.StatusServiceUnavailable, code: "no_healthy_account",
		err: errors.New("all accounts are temporarily unavailable, please retry later")}
	var ue *upstream.Error
	switch {
	case lastErr == nil && slot.timedOut:
		msg, _ := h.busyError(slot)
		out.err = errors.New(msg)
	case errors.As(lastErr, &ue):
		out.code = "video_failed"
		if ue.Kind == upstream.ErrSoftRate {
			out.status, out.code = http.StatusTooManyRequests, "rate_limit_exceeded"
		}
		if s := strings.TrimSpace(ue.Msg); s != "" {
			out.err = errors.New(s)
		}
	}
	return out
}

// videoTask POST /v1/videos/tasks。
func (h *Handler) videoTask(w http.ResponseWriter, r *http.Request) {
	body, err := readRequestBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var req videoTaskBody
	if err := json.Unmarshal(body, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "request body is not valid JSON: "+err.Error())
		return
	}
	if strings.TrimSpace(req.TaskID) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "task_id is required")
		return
	}
	// 查询不换号：任务绑提交账号。uid 直取；不带 uid 时单号池直查，多号池要求带 uid。
	acct := h.videoTaskAccount(req.UID)
	if acct == nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request",
			"pass \"uid\" from the generations response to select the account that submitted the task")
		return
	}
	if acct.NeedsRefresh(h.cfg.RefreshSkew) {
		if err := h.cfg.Upstream.RefreshToken(acct); err != nil {
			writeOpenAIError(w, http.StatusBadGateway, "upstream_error", "refresh token: "+err.Error())
			return
		}
		_ = acct.SaveAtomic()
	}
	st, err := h.cfg.Upstream.VideoTask(r.Context(), acct, req.TaskID)
	if err != nil {
		var ue *upstream.Error
		if errors.As(err, &ue) {
			writeOpenAIError(w, ue.Status, "video_task_failed", ue.Msg)
			return
		}
		writeOpenAIError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	// 完成的那次查询记账：积分与视频 token 用量落到提交账号。模型名按查询请求体里
	// 带的 model 记（提交任务的客户端知道）；缺省记 "(video)"。
	if st.Status == "completed" && st.Usage != nil && st.Usage.Credit > 0 {
		h.noteVideoUsage(acct, videoTaskModel(req.Model), st)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task_id":      st.ID,
		"uid":          acct.UID,
		"nickname":     acct.Nickname,
		"status":       st.Status,
		"created_at":   st.CreatedAt,
		"completed_at": st.CompletedAt,
		"videos":       st.Videos,
		"usage":        st.Usage,
		"size":         st.Size,
	})
}

// videoTaskAccount 查询用的账号：uid 直取（healthy 即可，不占在途名额——查询是轻量读）；
// 不带 uid 时号池恰好只有一个可服务号就用它，否则要求带 uid。
func (h *Handler) videoTaskAccount(uid string) *auth.Auth {
	if uid != "" {
		if a := h.cfg.Pool.PickByUID(uid); a != nil {
			return a
		}
		return nil
	}
	uids := h.cfg.Pool.AvailableUIDs()
	if len(uids) != 1 {
		return nil
	}
	return h.cfg.Pool.PickByUID(uids[0])
}

// noteVideoUsage 记一次视频生成的用量与积分：用量时序（Usage.Add，模型列记视频模型名）
// + 账号台账（RecordTokenUsage，记 token 数与耗时）。视频没有文本 token，总量记
// output_video_tokens 供账本与用量页观测；credit 记积分消耗。
// 同一 task_id 只记一次：完成状态会被多轮轮询反复取到，按任务去重（进程内存集合；
// 重启后集合清空，若重启前已记账、重启后又被轮询，会再记一次——已知取舍，量级可控）。
func (h *Handler) noteVideoUsage(acct *auth.Auth, model string, st *upstream.VideoTaskStatus) {
	if st.Usage == nil {
		return
	}
	h.videoMu.Lock()
	if h.videoTasks == nil {
		h.videoTasks = make(map[string]bool)
	}
	dup := h.videoTasks[st.ID]
	h.videoTasks[st.ID] = true
	h.videoMu.Unlock()
	if dup {
		return
	}
	toks := st.Usage.OutputVideoTokens
	h.cfg.Pool.RecordTokenUsage(acct.UID, pool.TokenUsageDelta{
		Model:          model,
		HasTotalTokens: true,
		TotalTokens:    toks,
		HasLatencyMs:   true,
		LatencyMs:      videoGenLatencyMs(st),
	})
	if h.cfg.Usage != nil {
		h.cfg.Usage.Add(time.Now(), acct.Realm(), acct.UID, model, usage.Delta{
			TotalTokens: toks,
			HasTotal:    true,
			Credit:      st.Usage.Credit,
			HasCredit:   true,
			ModelRate:   h.cfg.Upstream.ModelRate(acct.Realm(), model),
			LatencyMs:   videoGenLatencyMs(st),
			HasLatency:  true,
		}, true)
	}
}

// videoGenLatencyMs 生成耗时：创建到完成的毫秒数；缺时间戳记 0（不误报速率）。
func videoGenLatencyMs(st *upstream.VideoTaskStatus) int64 {
	if st.CreatedAt <= 0 || st.CompletedAt < st.CreatedAt {
		return 0
	}
	return (st.CompletedAt - st.CreatedAt) * 1000
}

// videoTaskModel 查询请求里带的模型名（记账用）；缺省 "(video)"。
func videoTaskModel(model string) string {
	_, bare := resolveModel(model)
	if strings.TrimSpace(bare) == "" {
		return "(video)"
	}
	return bare
}

// videoOut 提交结果。
type videoOut struct {
	taskID string
	uid    string
	nick   string
	status int
	code   string
	err    error
}
