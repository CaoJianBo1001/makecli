/**
 * [INPUT]: 复用 client.go 的 Client.requestContext / checkGetResult / ErrNotFound，依赖 context 与 net/http
 * [OUTPUT]: 对外提供 BuildTask、终态常量及判定方法、GetBuildTask、GetBuildTaskContext 与固定 ID 查询 GetBuildTaskByIDContext
 * [POS]: internal/api 的构建服务（make-build-service）查询层：按 commitSha + environment 精确查询构建任务详情
 *        （POST /build/v1/build + X-Make-Target: MakeService.GetResource，网关前缀 /api/make 由 cmd 层补齐），
 *        供 `app deploy --status` 查询当前 HEAD 的构建任务，并供 deploy --wait 跟踪已推送的提交。
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
)

// BuildTask 是构建服务返回的构建任务详情（字段契约见 make-build-service 设计文档 §11）。
// 只收录 CLI 呈现所需字段；可选字段无值时服务端不返回，零值即「无」。
// ID 是 Build→Deploy 全链路的关联键（后续日志接口按它定位）。
type BuildTask struct {
	ID                int64  `json:"id"`
	OrgID             int64  `json:"-"` // Internal log routing identity; excluded from status output.
	AppKey            string `json:"appKey"`
	DeploymentVersion string `json:"deploymentVersion"`
	Environment       string `json:"environment"`
	Ref               string `json:"ref"`
	CommitSha         string `json:"commitSha"`
	CommitMessage     string `json:"commitMessage"`
	Status            string `json:"status"` // PENDING | RUNNING | SUCCESS | FAILED | CANCELED
	Phase             string `json:"phase"`  // RECEIVE | CLONE | DETECT | BUILD | PUSH | DEPLOY
	Image             string `json:"image"`
	ErrorCode         string `json:"errorCode"`
	ErrorMessage      string `json:"errorMessage"`
	CreateTime        string `json:"createTime"`
	StartTime         string `json:"startTime"`
	FinishTime        string `json:"finishTime"`
}

// 构建任务终态常量（status 全集另含 PENDING / RUNNING 两个进行态，无需具名——
// 调用方只关心「到没到终态」与「成没成功」两问，进行态从不被单独判等）。
const (
	BuildStatusSuccess  = "SUCCESS"
	BuildStatusFailed   = "FAILED"
	BuildStatusCanceled = "CANCELED"
)

// Finished 报告任务是否已达终态——`app deploy --wait` 轮询的停止条件。
// 状态机知识收口在 api 层，cmd 层不做状态字符串判等。
func (t *BuildTask) Finished() bool {
	switch t.Status {
	case BuildStatusSuccess, BuildStatusFailed, BuildStatusCanceled:
		return true
	default:
		return false
	}
}

// Succeeded 报告任务是否成功收尾（FAILED 与 CANCELED 都算未成功）。
func (t *BuildTask) Succeeded() bool {
	return t.Status == BuildStatusSuccess
}

// GetBuildTask 调用 MakeService.GetResource 按 commitSha + environment 精确查询构建任务详情。
// deploy 推送的是本地 HEAD，服务端 webhook 以 push 的 commit sha 建任务，
// 故 HEAD sha 即天然的任务定位键，无需用户抄任务 ID；同一 commit 可分别推到 beta / production
// 两个仓库各建一个任务，environment 用于在其中选定一个（值按服务端约定原样透传，调用方给 EnvBeta 等）。
// 任务不存在（尚未 deploy / webhook 未创建任务）返回 ErrNotFound；其余错误原样返回。
func (c *Client) GetBuildTask(commitSha, env string) (*BuildTask, error) {
	return c.GetBuildTaskContext(context.Background(), commitSha, env)
}

// GetBuildTaskContext is the cancellable task lookup used before following logs.
// Once resolved, callers retain the returned ID instead of selecting by SHA again.
func (c *Client) GetBuildTaskContext(ctx context.Context, commitSha, env string) (*BuildTask, error) {
	return c.getBuildTask(ctx, map[string]any{"commitSha": commitSha, "environment": env})
}

// GetBuildTaskByIDContext keeps log following attached to the originally selected task.
func (c *Client) GetBuildTaskByIDContext(ctx context.Context, id int64) (*BuildTask, error) {
	task, err := c.getBuildTask(ctx, map[string]any{"id": strconv.FormatInt(id, 10)})
	if err != nil {
		return nil, err
	}
	if task.ID != id {
		return nil, fmt.Errorf("build task response identity changed")
	}
	return task, nil
}

func (c *Client) getBuildTask(ctx context.Context, reqBody map[string]any) (*BuildTask, error) {
	var result struct {
		Code    int    `json:"code"`
		Message string `json:"msg"`
		Data    struct {
			BuildTask
			OrgID int64 `json:"orgId"`
		} `json:"data"`
	}
	if err := c.requestContext(ctx, http.MethodPost, "MakeService.GetResource", "/build/v1/build", reqBody, &result); err != nil {
		return nil, err
	}
	if err := checkGetResult(result.Code, result.Message, result.Data.ID != 0); err != nil {
		return nil, err
	}
	task := result.Data.BuildTask
	task.OrgID = result.Data.OrgID
	return &task, nil
}
