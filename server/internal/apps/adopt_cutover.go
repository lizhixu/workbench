package apps

import (
	"context"
	"fmt"
	"strings"

	"watchman/server/internal/rpc"
)

type adoptedParkedContainer struct {
	ID         string
	Name       string
	WasRunning bool
}

// quiesceAdoptedComposeSources stops and parks existing containers belonging to an
// adopted external Compose project (or advanced single container promoted to
// raw_compose) before running `docker compose -p watchman-<appID> up -d`.
// It NEVER runs `compose down -v` so host bind paths and Docker volumes stay intact.
func (e *Engine) quiesceAdoptedComposeSources(ctx context.Context, hub *rpc.Hub, app *Application, logBuf *logBuffer) ([]adoptedParkedContainer, error) {
	proj := strings.TrimSpace(app.AdoptComposeProject)
	adoptName := strings.TrimSpace(app.AdoptContainer)
	var filterFlag string
	var desc string
	switch {
	case proj != "":
		var appLookup func(id string) bool
		if e.store != nil {
			appLookup = func(id string) bool {
				_, ok := e.store.GetApp(id)
				return ok
			}
		}
		if isWatchmanComposeProject(proj, appLookup) {
			return nil, fmt.Errorf("拒绝接管 Watchman 自管项目 %s", proj)
		}
		filterFlag = shellQuote("label=com.docker.compose.project=" + proj)
		desc = "外部 Compose 项目 " + proj
	case adoptName != "":
		filterFlag = shellQuote("name=^/" + adoptName + "$")
		desc = "原容器 " + adoptName
	default:
		return nil, nil
	}

	// List target containers with their running state and any existing watchman.app label
	// so we never hijack a container owned by a different active Watchman app.
	listCmd := fmt.Sprintf(`docker ps -a --filter %s --format '{{.ID}}|{{.Names}}|{{.State}}|{{.Label "watchman.app"}}'`, filterFlag)
	res, err := execOnAgent(ctx, hub, "adopt-list-"+randomToken(4), listCmd, 20, deployStallSec, nil)
	if err != nil {
		return nil, fmt.Errorf("查询待接管来源（%s）失败: %w", desc, err)
	}
	if res.GetExitCode() != 0 {
		return nil, fmt.Errorf("查询待接管来源（%s）失败 (exit %d)", desc, res.GetExitCode())
	}

	var sources []adoptedParkedContainer
	for _, line := range strings.Split(strings.TrimSpace(string(res.GetStdout())), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 4)
		if len(parts) < 3 {
			continue
		}
		cid := strings.TrimSpace(parts[0])
		cname := strings.TrimPrefix(strings.TrimSpace(parts[1]), "/")
		cstate := strings.ToLower(strings.TrimSpace(parts[2]))
		ownerLabel := ""
		if len(parts) >= 4 {
			ownerLabel = strings.TrimSpace(parts[3])
		}
		if ownerLabel != "" && ownerLabel != app.ID && e.store != nil {
			if ownerApp, ok := e.store.GetApp(ownerLabel); ok {
				return nil, fmt.Errorf("容器 %s 已由应用「%s」纳管，拒绝接管", cname, ownerApp.Name)
			}
		}
		if cid == "" || cname == "" || strings.HasSuffix(cname, "-prev") {
			continue
		}
		sources = append(sources, adoptedParkedContainer{
			ID:         cid,
			Name:       cname,
			WasRunning: cstate == "running",
		})
	}
	if len(sources) == 0 {
		return nil, nil
	}

	logBuf.WriteString(fmt.Sprintf("$ quiesce adopted sources (%s, %d containers)\n", desc, len(sources)))
	var parked []adoptedParkedContainer
	for _, src := range sources {
		if src.WasRunning {
			logBuf.WriteString(fmt.Sprintf("停止原容器 %s 以便切换到 Compose 托管...\n", src.Name))
			if !e.stopOldContainer(ctx, hub, src.Name, logBuf) {
				// Restore any already-parked containers before failing.
				_ = e.restoreAdoptedComposeSources(hub, "", "", parked, logBuf)
				return nil, fmt.Errorf("停止原容器 %s 失败，已恢复之前停止的容器", src.Name)
			}
		}
		prevName := src.Name + "-prev"
		parkCmd := fmt.Sprintf("set -e; docker rm -f %[1]s 2>/dev/null || true; docker rename %[2]s %[1]s",
			shellQuote(prevName), shellQuote(src.ID))
		pRes, pErr := execOnAgent(ctx, hub, "adopt-park-"+randomToken(4), parkCmd, 30, deployStallSec, nil)
		if pErr != nil || pRes.GetExitCode() != 0 {
			if src.WasRunning {
				_, _ = execOnAgent(context.Background(), hub, "adopt-reup-"+randomToken(4), "docker start "+shellQuote(src.ID), 30, deployStallSec, nil)
			}
			_ = e.restoreAdoptedComposeSources(hub, "", "", parked, logBuf)
			return nil, fmt.Errorf("备份重命名原容器 %s 失败: %v", src.Name, firstErr(pErr, pRes))
		}
		parked = append(parked, src)
	}
	return parked, nil
}

// restoreAdoptedComposeSources tears down a failed/cancelled Compose rollout
// (without -v, preserving all volumes) and renames + restarts parked source
// containers back to their original names and states.
func (e *Engine) restoreAdoptedComposeSources(hub *rpc.Hub, composePath, projectName string, parked []adoptedParkedContainer, logBuf *logBuffer) string {
	if hub == nil {
		return ""
	}
	if composePath != "" && projectName != "" {
		downCmd := fmt.Sprintf("docker compose -f %s -p %s down", shellQuote(composePath), shellQuote(projectName))
		_, _ = execOnAgent(context.Background(), hub, "adopt-down-"+randomToken(4), downCmd, 60, deployStallSec, nil)
	}
	if len(parked) == 0 {
		return ""
	}
	allOK := true
	var restoredNames []string
	for i := len(parked) - 1; i >= 0; i-- {
		src := parked[i]
		var script string
		if src.WasRunning {
			script = fmt.Sprintf("set -e; docker rename %s %s; docker start %s",
				shellQuote(src.ID), shellQuote(src.Name), shellQuote(src.ID))
		} else {
			script = fmt.Sprintf("set -e; docker rename %s %s",
				shellQuote(src.ID), shellQuote(src.Name))
		}
		res, err := execOnAgent(context.Background(), hub, "adopt-restore-"+randomToken(4), script, 60, deployStallSec, nil)
		if err != nil || res.GetExitCode() != 0 {
			allOK = false
			logBuf.WriteString(fmt.Sprintf("WARN: 恢复原容器 %s 失败: %v\n", src.Name, firstErr(err, res)))
			continue
		}
		restoredNames = append(restoredNames, src.Name)
	}
	if allOK && len(restoredNames) > 0 {
		logBuf.WriteString(fmt.Sprintf("已回滚：原容器已恢复并还原名称（%s）\n", strings.Join(restoredNames, "、")))
		return "（原容器已恢复运行）"
	}
	return "（部分原容器恢复失败，请在 Docker 页检查 -prev 容器）"
}
