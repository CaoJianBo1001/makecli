/**
 * [INPUT]: 依赖 cmd/client、cmd/git、cmd/output、internal/api 的应用、仓库、构建与部署查询，以及 go-git 和 cobra。
 * [OUTPUT]: newDeployCmd，供 clone 复用的 Beta 仓库定位和 Manifest 解析，以及供 promote 使用的环境 URL 查询。
 * [POS]: 通过本地门控后捕获待推送提交，写入固定 Beta 分支。--wait 跟踪本次推送的提交，--status 只查询当前 HEAD 的 BuildTask。
 *        BuildTask 成功后只在同租户、App、环境和提交均匹配且为 Ready 时附带对应 URL。
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

// deploy 只推 beta：production 没有本地 push 入口，只能经 app promote 从 beta 发布——
// 「先 beta 后 production」由此成为结构约束（词汇 beta ⇄ 服务端 preview 的翻译收口在 internal/api）
const envBeta = api.EnvBeta

// deployBranch 是构建流水线 webhook 监听的固定远端分支。
// 部署只推送到此分支——分支名是服务端约定，不是用户可调旋钮。
const deployBranch = "main"

// anonymousRemote 是 go-git 临时 remote 的固定名（CreateRemoteAnonymous 约定值），
// 仅存在于内存、不写进 .git/config，用完即弃——cloneUrl 每次部署才解析，不该污染用户仓库配置。
const anonymousRemote = "anonymous"

// gitPushFunc 为包级可打桩变量，单测替换以隔离真实网络推送（本地仓库门控不打桩，跑真 go-git）
var gitPushFunc = pushHead

// errBuildFailed / errWaitTimeout 是 --wait 的语义化退出码哨兵（main 经 ExitCode 翻译为 2 / 124），
// 让 CI 与 agent 用退出码即可区分「构建失败」与「超时未完成」，无需解析文本。
var (
	errBuildFailed = errors.New("构建未成功")
	errWaitTimeout = errors.New("等待构建超时")
)

// buildPollInterval 是 --wait 的轮询间隔，包级变量供单测调小。
// 3s 对 CLI 已够实时；构建分钟级，更密只是徒增请求。
var buildPollInterval = 3 * time.Second

// defaultWaitTimeout 是 --wait 的缺省超时。有界等待是硬约束——无界阻塞对 CI 与
// agent 都是故障模式（agent 的工具调用有自己的超时上限，挂死比失败更贵）。
const defaultWaitTimeout = 5 * time.Minute

func newDeployCmd() *cobra.Command {
	var force bool
	var status bool
	var wait bool
	var timeout time.Duration
	var output string

	cmd := &cobra.Command{
		Use:   "deploy",
		Short: "Push an app's committed code to Make Beta",
		Long: `Push the committed code to the paired Beta repository.
The push receipt records the full SHA accepted by the repository.
--status queries the BuildTask for the current HEAD without pushing.
For a one-shot query, exit 0 means the query succeeded. Read the task status
from its response. With --wait, exit 0 means the build succeeded, 2 means it
failed or was canceled, and 124 means the local wait timed out.

To confirm Beta Ready, use makecli app info <appKey> --output json with the
same context and profile. Match the tenant, App, Beta pair and full commit SHA.
Verify runtime configuration separately when it was explicitly applied.
Before resuming with --status --wait, confirm HEAD still matches the pushed SHA.
If HEAD changed, check the original SHA with logs deploy and the App overview.`,
		Example: `  makecli app deploy --context <context> --profile <profile>
  makecli app deploy --wait --context <context> --profile <profile>
  makecli app deploy --status --output json --context <context> --profile <profile>
  makecli app info <appKey> --output json --context <context> --profile <profile>`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// 无 --status 时 json 不合法：auto 直接落回 table（agent 跑 deploy 也该拿到推送日志，而不是报错）
			if !status && output == outputAuto {
				output = outputTable
			}
			format, err := resolveOutputFormat(output)
			if err != nil {
				return err
			}
			output = format
			if output == outputJSON && !status {
				return errors.New("--output json 需要与 --status 搭配（deploy 的推送输出会混入 stdout）")
			}
			if cmd.Flags().Changed("timeout") && !wait {
				return errors.New("--timeout 需要与 --wait 搭配")
			}
			if wait && timeout <= 0 {
				return errors.New("--timeout must be positive")
			}
			if status {
				return runDeployStatus(wait, timeout, output)
			}
			pushed, err := runDeploy(force)
			if err != nil || !wait {
				return err
			}
			client, err := newClientFromProfile()
			if err != nil {
				return err
			}
			return waitAndRenderBuild(client, pushed.appKey, pushed.commit.String(), timeout, output)
		},
	}

	cmd.Flags().BoolVar(&force, "force", false, "force push")
	cmd.Flags().BoolVar(&status, "status", false, "query the BuildTask for the current HEAD without pushing")
	cmd.Flags().BoolVar(&wait, "wait", false, "block until the build reaches a terminal state (SUCCESS/FAILED/CANCELED)")
	cmd.Flags().DurationVar(&timeout, "timeout", defaultWaitTimeout, "max time to wait for the build (requires --wait)")
	cmd.Flags().StringVar(&output, "output", outputAuto, outputFlagUsage+"; json requires --status")
	return cmd
}

// runDeploy 在本地 Git 门控通过后捕获 HEAD，再准备 Beta 仓库并推送该提交。
// 本地门控刻意在网络调用之前：脏工作树 / 无仓库 / 无提交都不该先白跑一趟仓库准备，
// 提示用户先 commit 即可，零网络往返。
func runDeploy(force bool) (pushedDeployment, error) {
	appKey, err := appKeyFromDSL()
	if err != nil {
		return pushedDeployment{}, err
	}

	// 本地先行门控：仓库须已 init、有提交、工作树干净——否则报错让用户先 commit（网络之前）
	repo, err := openRepo()
	if err != nil {
		return pushedDeployment{}, err
	}
	if err := assertDeployable(repo); err != nil {
		return pushedDeployment{}, err
	}
	head, err := repo.Head()
	if err != nil {
		return pushedDeployment{}, fmt.Errorf("读取待推送的 HEAD 失败: %w", err)
	}

	cloneURL, token, err := betaRepoURL(appKey)
	if err != nil {
		return pushedDeployment{}, err
	}

	fmt.Printf("%-12s %s\n", "App:", appKey)
	fmt.Printf("%-12s %s\n", "Environment:", envBeta)

	if err := gitPushFunc(repo, head, cloneURL, token, force); err != nil {
		return pushedDeployment{}, err
	}

	commit := head.Hash()
	fmt.Printf("Push completed for '%s' to %s (commit %s)\n", appKey, envBeta, commit)
	fmt.Printf("Check Beta Ready for this commit with makecli app info %s --output json in the same context/profile.\n", appKey)
	return pushedDeployment{appKey: appKey, commit: commit}, nil
}

type pushedDeployment struct {
	appKey string
	commit plumbing.Hash
}

// betaRepoURL 定位 app 的 beta 代码仓库地址，连同 git 传输用的 token 一并返回；deploy（push）与 clone（fetch）共用。
// 执行序：注册门控 → KeyForEnv(beta) → 幂等准备仓库 → cloneUrl。
//   - app 身份真相在 Meta Server——先确认已注册，否则只 init 过的本地工程也能推成功，
//     留下「有仓库、无 app」的孤儿状态（app list 看不到）；网络门控刻意在建仓库之前，不为不存在的 app 建孤儿仓库。
//   - beta 环境由配对中的哪个 app 承载（prod 的 beta 挂在 pairAppKey 上，beta app 就是自己），仓库也在那个 app 名下。
//   - CreateResource 幂等：组织/仓库不存在则创建，存在则复用。
//   - cloneURL 含内部组织 id 与仓库主机，是实现细节——只用于 git 传输，不向用户展示。
func betaRepoURL(appKey string) (cloneURL, token string, err error) {
	app, err := assertAppRegistered(appKey)
	if err != nil {
		return "", "", err
	}
	targetKey, err := app.KeyForEnv(envBeta)
	if err != nil {
		return "", "", err
	}
	client, token, err := newRepoClientFromProfile()
	if err != nil {
		return "", "", err
	}
	repoInfo, err := client.CreateRepository(targetKey)
	if err != nil {
		return "", "", fmt.Errorf("准备代码仓库失败: %w", err)
	}
	cloneURL = repoInfo.CloneURL()
	if cloneURL == "" {
		return "", "", fmt.Errorf("服务端未返回 app '%s'（%s 环境）的仓库地址", targetKey, envBeta)
	}
	return cloneURL, token, nil
}

// runDeployStatus 查询当前 HEAD 提交的构建进度（wait=true 时阻塞至构建终态）。
// deploy 推的是 HEAD、构建服务以 push 的 commit sha 建任务，故本地 HEAD sha
// 即天然的任务定位键——无需让用户抄任务 ID，重跑即幂等地重新接上同一次构建。
// 工程定位与 deploy 同源（app.yaml + git 仓库门控），保证「在哪能 deploy，就在哪能查进度」。
func runDeployStatus(wait bool, timeout time.Duration, output string) error {
	appKey, err := appKeyFromDSL()
	if err != nil {
		return err
	}
	repo, err := openRepo()
	if err != nil {
		return err
	}
	head, err := repo.Head()
	if err != nil {
		return fmt.Errorf("仓库尚无提交：先 commit 并 makecli app deploy 后再查询进度")
	}
	sha := head.Hash().String()

	client, err := newClientFromProfile()
	if err != nil {
		return err
	}
	if wait {
		return waitAndRenderBuild(client, appKey, sha, timeout, output)
	}
	task, err := client.ForApp(appKey).GetBuildTask(sha, api.EnvBeta)
	if errors.Is(err, api.ErrNotFound) {
		return fmt.Errorf("commit %s 尚无构建任务：构建由 deploy 推送触发、服务端异步创建，请先 makecli app deploy 或稍后重试", shortSha(sha))
	}
	if err != nil {
		return fmt.Errorf("查询构建进度失败: %w", err)
	}
	return renderBuildResult(task, deploymentURLFor(client, appKey, sha, task), output)
}

// deploymentURLFor 只为总览中同一租户、应用、环境与提交的 Ready 记录补充 URL。
// 查询缺失或未就绪时，构建状态仍由原 BuildTask 返回。
func deploymentURLFor(client *api.Client, appKey, commitSha string, task *api.BuildTask) string {
	if !task.Succeeded() || task.CommitSha != commitSha || task.OrgID <= 0 {
		return ""
	}
	overview, err := client.GetDeploymentOverview(appKey)
	if err != nil || overview.AppKey != appKey || overview.TenantID != strconv.FormatInt(task.OrgID, 10) {
		return ""
	}
	deployment := overview.Env(task.Environment)
	if deployment == nil || deployment.Status != "Ready" || deployment.CommitSha != commitSha {
		return ""
	}
	return deployment.URL
}

// envURLFor 取 app 指定环境的访问地址（部署总览接口）；总览查询失败或该环境从未部署返回空串。
// 供 promote 获取环境访问地址，任何失败都不影响主输出。
func envURLFor(client *api.Client, appKey, env string) string {
	overview, err := client.GetDeploymentOverview(appKey)
	if err != nil {
		return ""
	}
	if e := overview.Env(env); e != nil {
		return e.URL
	}
	return ""
}

// waitAndRenderBuild 阻塞轮询指定提交的构建任务至终态，再渲染结果。
// json 模式下进度行走 stderr、stdout 只留最终状态对象，保持机器可解析；
// 未成功以 errBuildFailed 上抛（退出码 2）——渲染先于报错，失败详情不丢。
func waitAndRenderBuild(client *api.Client, appKey, sha string, timeout time.Duration, output string) error {
	progress := io.Writer(os.Stdout)
	if output == outputJSON {
		progress = os.Stderr
	}
	_, _ = fmt.Fprintf(progress, "Waiting for build of %s (timeout %s) ...\n", shortSha(sha), timeout)

	task, err := waitForBuild(client.ForApp(appKey), sha, timeout, progress)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(progress)
	if err := renderBuildResult(task, deploymentURLFor(client, appKey, sha, task), output); err != nil {
		return err
	}
	if !task.Succeeded() {
		return fmt.Errorf("%w（status: %s）", errBuildFailed, task.Status)
	}
	return nil
}

// waitForBuild 轮询 GetBuildTask 直到终态或超时。ErrNotFound 视为「任务尚未创建」继续等——
// push 后 webhook 异步建任务有窗口期，立即报错会制造假失败；由 timeout 统一兜底。
// 进度只在 status/phase 跃迁时打一行，不逐次刷屏（每个字节都会进 CI 日志与 agent 上下文）。
func waitForBuild(client *api.Client, sha string, timeout time.Duration, progress io.Writer) (*api.BuildTask, error) {
	deadline := time.Now().Add(timeout)
	lastLabel := ""
	for {
		task, err := client.GetBuildTask(sha, api.EnvBeta)
		if err != nil && !errors.Is(err, api.ErrNotFound) {
			return nil, fmt.Errorf("查询构建进度失败: %w", err)
		}
		label := "task not created yet"
		if err == nil {
			label = task.Status
			if task.Phase != "" {
				label += " / " + task.Phase
			}
		}
		if label != lastLabel {
			_, _ = fmt.Fprintf(progress, "  %s\n", label)
			lastLabel = label
		}
		if err == nil && task.Finished() {
			return task, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w（%s）：提交 %s 的最后状态为 %s。沿用原 context 和 profile。"+
				"HEAD 仍是该提交时用 makecli app deploy --status 查询构建任务。"+
				"HEAD 已变化时用 makecli logs deploy --app <原AppKey> --commit-sha %s 查询原提交的日志",
				errWaitTimeout, timeout, sha, lastLabel, sha)
		}
		time.Sleep(buildPollInterval)
	}
}

// buildStatusView 是构建状态的呈现视图：BuildTask 全字段平铺 + 成功后补充的环境访问 URL。
// 嵌入让 JSON 输出与线缆对象同形，url 仅在拿到时出现（omitempty）。
type buildStatusView struct {
	*api.BuildTask
	URL string `json:"url,omitempty"`
}

// renderBuildResult 按输出格式呈现构建任务：table 平铺渲染，json 输出平铺的状态视图对象。
func renderBuildResult(task *api.BuildTask, url, output string) error {
	if output == outputJSON {
		return writeJSON(buildStatusView{BuildTask: task, URL: url})
	}
	renderBuildStatus(task, url)
	return nil
}

// renderBuildStatus 平铺渲染构建任务详情（沿用 deploy 的 %-12s key-value 约定）。
// 可选字段（版本/镜像/错误/时间/URL）无值不渲染行，成功与失败共用同一张行表——
// Error 行只在失败任务、URL 行只在成功任务上自然出现，无需按 status 分支。
func renderBuildStatus(task *api.BuildTask, url string) {
	commit := shortSha(task.CommitSha)
	if task.CommitMessage != "" {
		commit += "  " + task.CommitMessage
	}
	rows := []struct{ label, value string }{
		{"App:", task.AppKey},
		{"Environment:", api.DisplayEnv(task.Environment)},
		{"Build:", fmt.Sprintf("#%d", task.ID)},
		{"Version:", task.DeploymentVersion},
		{"Commit:", commit},
		{"Status:", task.Status},
		{"Phase:", task.Phase},
		{"Error:", formatBuildError(task)},
		{"Image:", task.Image},
		{"Created:", task.CreateTime},
		{"Started:", task.StartTime},
		{"Finished:", task.FinishTime},
		{"URL:", url},
	}
	for _, r := range rows {
		if r.value != "" {
			fmt.Printf("%-12s %s\n", r.label, r.value)
		}
	}
}

// formatBuildError 把失败任务的错误码与错误信息拼成单行；两者皆空返回空串（该行不渲染）。
func formatBuildError(task *api.BuildTask) string {
	if task.ErrorCode != "" && task.ErrorMessage != "" {
		return fmt.Sprintf("[%s] %s", task.ErrorCode, task.ErrorMessage)
	}
	return task.ErrorCode + task.ErrorMessage
}

// shortSha 取 7 位短 sha 用于展示（git 惯例），过短原样返回。
func shortSha(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// appKeyFromDSL 从工程内 apps/dsl/app.yaml 读取 app key。
// app.yaml 是 app 身份的单一真相源（create 写出、apply/diff 读回），
// deploy 据此定位部署目标——目录可随意改名而部署仓库稳定，无需 --app 旋钮。
// 文件缺失给可操作错误：要么不在 app 工程根目录，要么尚未 makecli app create。
func appKeyFromDSL() (string, error) {
	if _, err := os.Stat(appDSLPath); err != nil {
		return "", fmt.Errorf("%s not found: run deploy from the app project root (or create it with `makecli app create`)", appDSLPath)
	}
	return appKeyFromManifest(appDSLPath)
}

// appKeyFromManifest 读取指定 app.yaml 的 key 并校验格式（deploy 读工程根、clone 读目标目录，同一读法）。
func appKeyFromManifest(path string) (string, error) {
	manifest, err := loadAppManifestFromFile(path)
	if err != nil {
		return "", err
	}
	if err := validResourceKey(manifest.Key); err != nil {
		return "", fmt.Errorf("invalid app key in %s: %w", path, err)
	}
	return manifest.Key, nil
}

// assertAppRegistered 确认 appKey 已在 Meta Server 注册为 App。
// deploy 推的是代码仓库，但 app 身份的真相在 Meta Server——跳过此关，
// 一个只 `app init` 过、从未 `app create` 的 key 也能 push 成功，留下「有仓库、无 app」
// 的孤儿状态。故 push 之前先 GetApp 把关：不存在给可操作错误指引按 app.yaml 注册远端
// （-f 形式取 app.yaml 里的精确 key，不像裸 key 会误建子目录），其余错误（网络/服务端）
// 原样上抛、绝不放行。
func assertAppRegistered(appKey string) (*api.App, error) {
	client, err := newClientFromProfile()
	if err != nil {
		return nil, err
	}
	app, err := client.GetApp(appKey)
	if err != nil {
		if errors.Is(err, api.ErrNotFound) {
			return nil, fmt.Errorf("app '%s' 尚未在 Make 平台注册，请先创建: makecli app create -f %s", appKey, appDSLPath)
		}
		return nil, fmt.Errorf("校验 app 是否存在失败: %w", err)
	}
	return app, nil
}

// pushHead 把 head 指向的提交推送到临时 remote 的固定部署分支。
// 用匿名 remote 承载 cloneUrl（不落 .git/config）；token 走 HTTP BasicAuth(make:<token>)；
// up-to-date（远端已是该提交）视为成功，不当错误。
func pushHead(repo *git.Repository, head *plumbing.Reference, cloneURL, token string, force bool) error {
	commit := head.Hash()
	if _, err := repo.CommitObject(commit); err != nil {
		return fmt.Errorf("读取待推送提交 %s 失败: %w", commit, err)
	}
	remote, err := repo.CreateRemoteAnonymous(&config.RemoteConfig{
		Name: anonymousRemote,
		URLs: []string{cloneURL},
	})
	if err != nil {
		return fmt.Errorf("准备推送目标失败: %w", err)
	}

	// 按捕获的提交对象推送。执行期间移动本地分支不会改变本次推送内容。
	refspec := config.RefSpec(fmt.Sprintf("%s:refs/heads/%s", commit, deployBranch))
	fmt.Printf("Pushing %s -> %s ...\n", shortSha(commit.String()), deployBranch)
	err = remote.Push(&git.PushOptions{
		RemoteName: anonymousRemote,
		RefSpecs:   []config.RefSpec{refspec},
		Auth:       &http.BasicAuth{Username: "make", Password: token},
		Force:      force,
		Progress:   os.Stdout,
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return fmt.Errorf("git push 失败: %w", err)
	}
	return nil
}
