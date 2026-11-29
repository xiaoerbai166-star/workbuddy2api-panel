// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

// video.go 视频生成：POST {入口}/v2/videos/generations 提交、POST {入口}/v2/videos/tasks 轮询。
//
// 依据：国内版桌面端 5.9.3 内置 CLI 2.165.0 的 VideoGen 工具（cli/dist/codebuddy-lite-wb.mjs 的
// VideoService），2026-11-30 用 7866 测试账号真实提交任务实测核对：
//   - 提交 POST /v2/videos/generations，体 {model, prompt, watermark, seconds?, image_url?, last_image_url?,
//     reference_images?, reference_videos?, reference_audios?, extra_parameters?}，回 {code:0, data:{id}}；
//     任务 id 在 data.id（官方 CLI 的 TS 注释写 task_id，实际响应字段是 id）。
//   - 轮询 POST /v2/videos/tasks，体 {task_id}，回 {code:0, data:{id, status, created_at, completed_at,
//     data:[{url}], usage:{output_video_duration, output_video_tokens, credit}, size}}——成片数组在
//     data.data（官方 CLI 的 TS 注释写 videos，实际响应字段是 data）。
//   - 计费实测：minimax-video-h3 4s = 20 万 video token = 68 积分；kling-video-v3 4s 按 5s 计 = 36 万 token = 122.4 积分。
//
// 网关职责：不选号（server 层做）、不管轮询节奏（客户端 POST /v1/videos/tasks 自行轮询）。
// 任务不落库：上游按 task_id 查询，网关不需要保存任务列表。
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/yreidev/workbuddy2api-panel/internal/auth"
	"github.com/yreidev/workbuddy2api-panel/internal/session"
)

const (
	videoGeneratePath = "/v2/videos/generations"
	videoTaskPath     = "/v2/videos/tasks"
	// videoRequestTimeout 提交与单次查询的网络上限。生成本身异步（实测 4s 成片约 70~350s），
	// 由客户端轮询，网关每次只受这个上限约束。
	videoRequestTimeout = 60 * time.Second
)

// VideoReference 参考素材（图 9 / 视频 3 / 音频 3，各模型上限不同，由上游校验）。
type VideoReference struct {
	ImageURL string `json:"image_url,omitempty"`
	VideoURL string `json:"video_url,omitempty"`
	AudioURL string `json:"audio_url,omitempty"`
}

// VideoRequest 一次视频生成提交，字段同官方 VideoGen 工具的入参。
type VideoRequest struct {
	Model           string           `json:"model"`
	Prompt          string           `json:"prompt"`
	Watermark       bool             `json:"watermark"`
	Seconds         int              `json:"seconds,omitempty"`
	ImageURL        string           `json:"image_url,omitempty"`        // 首帧模式（与参考图互斥）
	LastImageURL    string           `json:"last_image_url,omitempty"`   // 尾帧
	ReferenceImages []VideoReference `json:"reference_images,omitempty"` // 参考图模式
	ReferenceVideos []VideoReference `json:"reference_videos,omitempty"`
	ReferenceAudios []VideoReference `json:"reference_audios,omitempty"`
	Extra           map[string]any   `json:"extra_parameters,omitempty"` // resolution / aspect_ratio / enable_audio
}

// VideoTaskStatus 一次任务查询的结果（VideoItem 数组的 json 字段照上游响应原样是 data；
// 2026-11-30 实测任务对象形如 {id,status,created_at,completed_at,data:[{url}],usage,size}）。
type VideoTaskStatus struct {
	ID          string      `json:"id"`
	Status      string      `json:"status"` // queued / in_progress / completed / failed
	CreatedAt   int64       `json:"created_at,omitempty"`
	CompletedAt int64       `json:"completed_at,omitempty"`
	Videos      []VideoItem `json:"data,omitempty"` // 成片下载链接（COS 签名直链，12h 有效）
	Usage       *VideoUsage `json:"usage,omitempty"`
	Size        string      `json:"size,omitempty"`
}

// VideoItem 一条成片。
type VideoItem struct {
	URL string `json:"url"`
}

// VideoUsage 计费观测。
type VideoUsage struct {
	OutputVideoDuration int64   `json:"output_video_duration"`
	OutputVideoTokens   int64   `json:"output_video_tokens"`
	Credit              float64 `json:"credit"`
}

// VideoGenerate 提交一次视频生成，返回任务 id。不选号（server 层做）。
func (c *Client) VideoGenerate(ctx context.Context, a *auth.Auth, req VideoRequest) (string, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, videoRequestTimeout)
	defer cancel()
	hreq, err := newAccountRequest(ctx, a, http.MethodPost, c.chatBase(a)+videoGeneratePath, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	c.videoHeaders(hreq, a)
	data, err := c.doJSON(hreq)
	if err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("video: parse response: %w", err)
	}
	if out.ID == "" {
		return "", fmt.Errorf("video: response missing task id")
	}
	return out.ID, nil
}

// VideoTask 查询一次任务状态。taskID 是提交时返回的 data.id。
func (c *Client) VideoTask(ctx context.Context, a *auth.Auth, taskID string) (*VideoTaskStatus, error) {
	body, _ := json.Marshal(map[string]string{"task_id": taskID})
	ctx, cancel := context.WithTimeout(ctx, videoRequestTimeout)
	defer cancel()
	hreq, err := newAccountRequest(ctx, a, http.MethodPost, c.chatBase(a)+videoTaskPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.videoHeaders(hreq, a)
	data, err := c.doJSON(hreq)
	if err != nil {
		return nil, err
	}
	var st VideoTaskStatus
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("video: parse task status: %w", err)
	}
	if st.ID == "" {
		st.ID = taskID
	}
	return &st, nil
}

// videoHeaders 官方 CLI VideoService 的请求头族：请求框架的公共形状（frameworkHeaders 的核心集）
// + 内置 CLI 的 UA。视频生成由 CLI 进程发起（经官方请求框架），与对话同为 CLI UA。
func (c *Client) videoHeaders(req *http.Request, a *auth.Auth) {
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("X-Request-ID", session.NewMessageID())
	req.Header.Set("X-Product", deploymentType)
	req.Header.Set("User-Agent", c.userAgent(a))
	if at := a.AccessTokenValue(); at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
	}
	if a.UID != "" {
		req.Header.Set("X-User-Id", a.UID)
	}
}
