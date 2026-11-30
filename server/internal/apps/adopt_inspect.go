package apps

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"

	"watchman/server/internal/rpc"
)

// ContainerInspectFunc executes the read-only host container inspection script
// and returns raw delimited stdout sections. Injected in tests.
type ContainerInspectFunc func(ctx context.Context, hostID, container string) (string, error)

// SetContainerInspector overrides host container inspection (used in tests).
func (h *AppHandlers) SetContainerInspector(fn ContainerInspectFunc) {
	h.containerInspector = fn
}

type inspectContainerReq struct {
	HostID    string `json:"host_id" binding:"required"`
	Container string `json:"container" binding:"required"`
}

// ContainerAdoptPlan is the structured takeover blueprint derived from a live
// container (and, for external Compose stacks, its sibling containers) via
// read-only host inspection.
type ContainerAdoptPlan struct {
	HostID                string            `json:"host_id"`
	ContainerID           string            `json:"container_id"`
	ContainerName         string            `json:"container_name"`
	ContainerState        string            `json:"container_state"`
	RecommendedSourceType string            `json:"recommended_source_type"` // "image" | "raw_compose"
	PromotionReasons      []string          `json:"promotion_reasons,omitempty"`
	AlreadyManagedAppID   string            `json:"already_managed_app_id,omitempty"`
	AlreadyManagedAppName string            `json:"already_managed_app_name,omitempty"`
	WasOrphanWatchman     bool              `json:"was_orphan_watchman,omitempty"`
	AdoptContainer        string            `json:"adopt_container,omitempty"`
	AdoptComposeProject   string            `json:"adopt_compose_project,omitempty"`
	ComposeServicesCount  int               `json:"compose_services_count,omitempty"`
	Name                  string            `json:"name"`
	Image                 string            `json:"image"`
	Ports                 []PortMapping     `json:"ports,omitempty"`
	EnvVars               map[string]string `json:"env_vars,omitempty"`
	Volumes               []string          `json:"volumes,omitempty"`
	ComposeContent        string            `json:"compose_content,omitempty"`
	Warnings              []string          `json:"warnings,omitempty"`
}

const (
	inspectMarkErr       = "===WATCHMAN_ERR==="
	inspectMarkContainer = "===WATCHMAN_CONTAINER==="
	inspectMarkImage     = "===WATCHMAN_IMAGE==="
	inspectMarkProject   = "===WATCHMAN_PROJECT==="
)

func buildContainerInspectScript(container string) string {
	return fmt.Sprintf(`set +e
TARGET=%s
CJSON=$(docker inspect "$TARGET" 2>&1)
RC=$?
if [ "$RC" -ne 0 ]; then
  echo "%s"
  printf '%%s\n' "$CJSON"
  exit 0
fi
echo "%s"
printf '%%s\n' "$CJSON"
PROJ=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.project"}}' "$TARGET" 2>/dev/null)
IDS=""
if [ -n "$PROJ" ]; then
  IDS=$(docker ps -aq --filter "label=com.docker.compose.project=$PROJ" 2>/dev/null)
  if [ -n "$IDS" ]; then
    echo "%s"
    docker inspect $IDS 2>/dev/null || true
  fi
fi
if [ -n "$IDS" ]; then
  IMG_IDS=$(docker inspect --format '{{.Image}}' $IDS 2>/dev/null | sort -u)
else
  IMG_IDS=$(docker inspect --format '{{.Image}}' "$TARGET" 2>/dev/null)
fi
if [ -n "$IMG_IDS" ]; then
  echo "%s"
  docker image inspect $IMG_IDS 2>/dev/null || true
fi`, shellQuote(container), inspectMarkErr, inspectMarkContainer, inspectMarkProject, inspectMarkImage)
}

func (h *AppHandlers) inspectContainer(c *gin.Context) {
	if !requireProbeRole(c) || !checkProbeRate(c) {
		return
	}
	var req inspectContainerReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供目标主机与容器名"})
		return
	}
	hostID := strings.TrimSpace(req.HostID)
	container := strings.TrimSpace(req.Container)
	if hostID == "" || container == "" || len(container) > 256 || strings.HasPrefix(container, "-") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "主机 ID 或容器名称格式非法"})
		return
	}

	pctx, cancel := context.WithTimeout(c.Request.Context(), 25*time.Second)
	defer cancel()

	var raw string
	var err error
	var hostIsWindows bool
	if h.containerInspector != nil {
		raw, err = h.containerInspector(pctx, hostID, container)
	} else {
		if h.reg == nil {
			c.JSON(http.StatusOK, gin.H{"data": nil, "error": "主机连接注册表未初始化"})
			return
		}
		hub := h.reg.Hub(hostID)
		if hub == nil {
			c.JSON(http.StatusOK, gin.H{"data": nil, "error": "目标主机 Agent 不在线"})
			return
		}
		if ag := h.reg.GetAgent(hostID); ag != nil && strings.EqualFold(ag.OS, "windows") {
			hostIsWindows = true
		}
		raw, err = runHostContainerInspect(pctx, hub, container)
	}
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"data": nil, "error": err.Error()})
		return
	}

	plan, parseErr := h.parseAndBuildAdoptPlan(hostID, raw, hostIsWindows)
	if parseErr != nil {
		c.JSON(http.StatusOK, gin.H{"data": nil, "error": parseErr.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": plan})
}

func runHostContainerInspect(ctx context.Context, hub *rpc.Hub, container string) (string, error) {
	res, err := execOnAgent(ctx, hub, "adopt-inspect-"+randomToken(4), buildContainerInspectScript(container), 25, 0, nil)
	if err != nil {
		return "", fmt.Errorf("探测容器信息失败: %w", err)
	}
	if res.GetExitCode() != 0 {
		msg := strings.TrimSpace(string(res.GetStderr()))
		if msg == "" {
			msg = strings.TrimSpace(string(res.GetStdout()))
		}
		return "", fmt.Errorf("读取主机容器信息失败 (exit %d): %s", res.GetExitCode(), msg)
	}
	return string(res.GetStdout()), nil
}

type dockerInspectContainer struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	Image  string `json:"Image"`
	Config struct {
		Image        string              `json:"Image"`
		Env          []string            `json:"Env"`
		Cmd          []string            `json:"Cmd"`
		Entrypoint   []string            `json:"Entrypoint"`
		WorkingDir   string              `json:"WorkingDir"`
		Labels       map[string]string   `json:"Labels"`
		ExposedPorts map[string]struct{} `json:"ExposedPorts"`
	} `json:"Config"`
	HostConfig struct {
		NetworkMode string   `json:"NetworkMode"`
		Privileged  bool     `json:"Privileged"`
		CapAdd      []string `json:"CapAdd"`
		Devices     []struct {
			PathOnHost        string `json:"PathOnHost"`
			PathInContainer   string `json:"PathInContainer"`
			CgroupPermissions string `json:"CgroupPermissions"`
		} `json:"Devices"`
		ExtraHosts    []string `json:"ExtraHosts"`
		ShmSize       int64    `json:"ShmSize"`
		RestartPolicy struct {
			Name              string `json:"Name"`
			MaximumRetryCount int    `json:"MaximumRetryCount"`
		} `json:"RestartPolicy"`
		PortBindings map[string][]struct {
			HostIP   string `json:"HostIp"`
			HostPort string `json:"HostPort"`
		} `json:"PortBindings"`
	} `json:"HostConfig"`
	NetworkSettings struct {
		Networks map[string]struct {
			Aliases []string `json:"Aliases"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		Mode        string `json:"Mode"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
	State struct {
		Status  string `json:"Status"`
		Running bool   `json:"Running"`
	} `json:"State"`
}

type dockerInspectImage struct {
	ID       string   `json:"Id"`
	RepoTags []string `json:"RepoTags"`
	Config   struct {
		Env        []string `json:"Env"`
		Cmd        []string `json:"Cmd"`
		Entrypoint []string `json:"Entrypoint"`
		WorkingDir string   `json:"WorkingDir"`
	} `json:"Config"`
}

func splitInspectSections(raw string) (errSec, containerSec, imageSec, projectSec string) {
	var cur string
	var bErr, bCont, bImg, bProj strings.Builder
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		switch trimmed {
		case inspectMarkErr:
			cur = inspectMarkErr
		case inspectMarkContainer:
			cur = inspectMarkContainer
		case inspectMarkImage:
			cur = inspectMarkImage
		case inspectMarkProject:
			cur = inspectMarkProject
		default:
			switch cur {
			case inspectMarkErr:
				bErr.WriteString(line)
				bErr.WriteByte('\n')
			case inspectMarkContainer:
				bCont.WriteString(line)
				bCont.WriteByte('\n')
			case inspectMarkImage:
				bImg.WriteString(line)
				bImg.WriteByte('\n')
			case inspectMarkProject:
				bProj.WriteString(line)
				bProj.WriteByte('\n')
			}
		}
	}
	return strings.TrimSpace(bErr.String()), strings.TrimSpace(bCont.String()), strings.TrimSpace(bImg.String()), strings.TrimSpace(bProj.String())
}

func (h *AppHandlers) parseAndBuildAdoptPlan(hostID, raw string, hostIsWindows bool) (*ContainerAdoptPlan, error) {
	errSec, contSec, imgSec, projSec := splitInspectSections(raw)
	if errSec != "" {
		return nil, fmt.Errorf("容器读取失败: %s", errSec)
	}
	if contSec == "" {
		return nil, fmt.Errorf("未返回容器详情，请确认目标容器存在且 Docker 服务正常")
	}

	var targets []dockerInspectContainer
	if err := json.Unmarshal([]byte(contSec), &targets); err != nil || len(targets) == 0 {
		return nil, fmt.Errorf("解析容器详情失败，目标容器可能已被移除")
	}
	target := targets[0]

	var imgs []dockerInspectImage
	imagesByID := map[string]*dockerInspectImage{}
	if imgSec != "" && json.Unmarshal([]byte(imgSec), &imgs) == nil {
		for i := range imgs {
			if id := strings.TrimSpace(imgs[i].ID); id != "" {
				imagesByID[id] = &imgs[i]
			}
		}
	}
	baseImg := imagesByID[strings.TrimSpace(target.Image)]
	if baseImg == nil && len(imgs) > 0 {
		baseImg = &imgs[0]
	}

	var projContainers []dockerInspectContainer
	if projSec != "" {
		_ = json.Unmarshal([]byte(projSec), &projContainers)
	}

	cName := strings.TrimPrefix(strings.TrimSpace(target.Name), "/")
	if cName == "" {
		cName = shortID(target.ID)
	}
	cState := strings.TrimSpace(target.State.Status)
	if cState == "" {
		if target.State.Running {
			cState = "running"
		} else {
			cState = "unknown"
		}
	}

	if target.Config.Labels["watchman.managed"] == "proxy" || strings.HasPrefix(cName, "watchman-fwd-") {
		return nil, fmt.Errorf("该容器为系统托管基础设施容器（%s），无需纳入业务应用管理", cName)
	}

	composeProj := strings.TrimSpace(target.Config.Labels["com.docker.compose.project"])
	appLookup := func(id string) bool {
		if h.store == nil || id == "" {
			return false
		}
		_, ok := h.store.GetApp(id)
		return ok
	}
	isOwnWatchmanProj := isWatchmanComposeProject(composeProj, appLookup)

	plan := &ContainerAdoptPlan{
		HostID:         hostID,
		ContainerID:    shortID(target.ID),
		ContainerName:  cName,
		ContainerState: cState,
		AdoptContainer: cName,
		Name:           suggestAppName(cName, composeProj, isOwnWatchmanProj),
	}
	if hostIsWindows {
		plan.Warnings = append(plan.Warnings, "目标主机为 Windows，应用中心构建与容器替换管线依赖 Linux/POSIX 环境，部署可能会失败")
	}

	// Guard against duplicate management of an already-managed app container.
	watchmanAppID := strings.TrimSpace(target.Config.Labels["watchman.app"])
	if watchmanAppID == "" && isOwnWatchmanProj {
		watchmanAppID = strings.TrimPrefix(composeProj, "watchman-")
	}
	if watchmanAppID != "" {
		if h.store != nil {
			if existing, ok := h.store.GetApp(watchmanAppID); ok {
				plan.AlreadyManagedAppID = existing.ID
				plan.AlreadyManagedAppName = existing.Name
			} else {
				plan.WasOrphanWatchman = true
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("原容器带有已删除应用（%s）的纳管标签，本次创建将重新纳入应用中心管理", watchmanAppID))
			}
		} else {
			plan.WasOrphanWatchman = true
		}
	}

	resolvedImage, imgWarn := resolveAdoptedImageRef(target.Config.Image, target.Image, baseImg)
	plan.Image = resolvedImage
	if imgWarn != "" {
		plan.Warnings = append(plan.Warnings, imgWarn)
	}

	// Extract ports, volumes, and image-diffed env vars for single-container preview & defaults.
	ports, portMeta := extractAdoptedPorts(target)
	plan.Ports = ports

	volumes, extVols, anonVols, tmpfsMounts := extractAdoptedMounts(target)
	plan.Volumes = volumes
	if len(anonVols) > 0 {
		plan.Warnings = append(plan.Warnings,
			fmt.Sprintf("检测到 %d 个 Docker 匿名卷（%s）：已按原卷 ID 保留绑定以避免丢数据，建议后续迁移为语义化具名卷或宿主机目录", len(anonVols), strings.Join(anonVols, "、")))
	}

	envVars, emptyEnvKeys, hasMultilineEnv, hasSecretEnv := extractAdoptedEnv(target.Config.Env, baseImg)
	plan.EnvVars = envVars
	if hasSecretEnv {
		plan.Warnings = append(plan.Warnings, "提取的环境变量中包含疑似密钥字段（创建后会按原值注入容器，可在详情页按需替换为凭据保险库引用）")
	}

	isExternalCompose := composeProj != "" && !isOwnWatchmanProj
	var reasons []string
	if isExternalCompose {
		plan.AdoptComposeProject = composeProj
		if len(projContainers) == 0 {
			projContainers = []dockerInspectContainer{target}
		}
		plan.ComposeServicesCount = len(projContainers)
		reasons = append(reasons, fmt.Sprintf("检测到外部 Compose 编排项目（%s，共 %d 个容器），保持同栈编排可避免拆散服务间网络依赖", composeProj, len(projContainers)))
	}

	if !isExternalCompose {
		reasons = append(reasons, detectSingleContainerPromoteReasons(target, baseImg, portMeta, tmpfsMounts, hasMultilineEnv)...)
	}

	if len(reasons) > 0 {
		plan.RecommendedSourceType = "raw_compose"
		plan.PromotionReasons = reasons
		stack := projContainers
		if len(stack) == 0 {
			stack = []dockerInspectContainer{target}
		}
		yamlStr, stackWarns, err := buildAdoptedComposeYAML(stack, target.ID, imagesByID, composeProj)
		if err != nil {
			plan.Warnings = append(plan.Warnings, "自动合成 Compose YAML 失败（"+err.Error()+"），请检查后手动补全")
			plan.RecommendedSourceType = "image"
		} else {
			plan.ComposeContent = yamlStr
			plan.Warnings = append(plan.Warnings, stackWarns...)
		}
	} else {
		plan.RecommendedSourceType = "image"
		if len(emptyEnvKeys) > 0 {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("标准镜像模式不支持空值环境变量，已跳过：%s", strings.Join(emptyEnvKeys, "、")))
		}
		_ = extVols
	}

	return plan, nil
}

var (
	hex64Re = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hexRe   = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
)

func shortID(id string) string {
	s := strings.TrimPrefix(strings.TrimSpace(id), "sha256:")
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// isWatchmanComposeProject distinguishes Watchman-managed stacks (whose
// projects take the form `watchman-<appID>` where appID starts with `app_` or
// matches an existing Application record) from unrelated user Compose folders
// happened to be named `watchman-*`.
func isWatchmanComposeProject(proj string, hasApp func(id string) bool) bool {
	if !strings.HasPrefix(proj, "watchman-") {
		return false
	}
	suffix := strings.TrimPrefix(proj, "watchman-")
	if strings.HasPrefix(suffix, "app_") {
		return true
	}
	return hasApp != nil && hasApp(suffix)
}

func suggestAppName(containerName, composeProj string, isOwnWatchmanProj bool) string {
	if composeProj != "" && !isOwnWatchmanProj {
		return composeProj
	}
	return strings.TrimPrefix(containerName, "/")
}

func resolveAdoptedImageRef(configImage, imageID string, baseImg *dockerInspectImage) (string, string) {
	ref := strings.TrimSpace(configImage)
	if ref != "" && !strings.HasPrefix(ref, "sha256:") && !hexRe.MatchString(ref) {
		return ref, ""
	}
	if baseImg != nil {
		for _, tag := range baseImg.RepoTags {
			tag = strings.TrimSpace(tag)
			if tag != "" && tag != "<none>:<none>" {
				return tag, fmt.Sprintf("原容器使用镜像摘要启动，已自动匹配本地标签 %s", tag)
			}
		}
	}
	if ref == "" {
		ref = strings.TrimSpace(imageID)
	}
	return ref, "原容器镜像无 Repo:Tag 标签（悬空或摘要启动），接管后可正常启动但升级前请指定镜像标签"
}

func parseEnvSlice(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}

func looksLikeSecretKey(k string) bool {
	upper := strings.ToUpper(k)
	for _, pat := range []string{"PASSWORD", "PASSWD", "SECRET", "TOKEN", "API_KEY", "APIKEY", "PRIVATE_KEY", "_KEY", "DSN", "AUTH"} {
		if strings.Contains(upper, pat) {
			return true
		}
	}
	return false
}

func extractAdoptedEnv(containerEnv []string, baseImg *dockerInspectImage) (vars map[string]string, emptyKeys []string, hasMultiline bool, hasSecret bool) {
	vars = map[string]string{}
	var imgEnv map[string]string
	if baseImg != nil {
		imgEnv = parseEnvSlice(baseImg.Config.Env)
	}
	for _, entry := range containerEnv {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(k) == "" {
			continue
		}
		if imgEnv != nil {
			if iv, exists := imgEnv[k]; exists && iv == v {
				continue
			}
		} else if k == "PATH" {
			continue
		}
		if k == "PATH" && imgEnv == nil {
			continue
		}
		if strings.TrimSpace(v) == "" {
			emptyKeys = append(emptyKeys, k)
			continue
		}
		if strings.ContainsAny(v, "\r\n") {
			hasMultiline = true
		}
		vars[k] = v
		if looksLikeSecretKey(k) {
			hasSecret = true
		}
	}
	return vars, emptyKeys, hasMultiline, hasSecret
}

type adoptedPortAnalysis struct {
	HasSpecificHostIP bool
	HasNonTCP         bool
	ComposeLines      []string
}

func extractAdoptedPorts(c dockerInspectContainer) ([]PortMapping, adoptedPortAnalysis) {
	var mappings []PortMapping
	var meta adoptedPortAnalysis

	keys := make([]string, 0, len(c.HostConfig.PortBindings))
	for k := range c.HostConfig.PortBindings {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	seenSingle := map[string]bool{}
	seenCompose := map[string]bool{}
	for _, k := range keys {
		cPortStr, proto, _ := strings.Cut(k, "/")
		if proto == "" {
			proto = "tcp"
		}
		cPort, err := strconv.Atoi(cPortStr)
		if err != nil || cPort <= 0 || cPort > 65535 {
			continue
		}
		bindings := c.HostConfig.PortBindings[k]
		if len(bindings) == 0 {
			continue
		}
		v4WildcardPorts := map[string]bool{}
		for _, b := range bindings {
			ip := strings.TrimSpace(b.HostIP)
			if ip == "" || ip == "0.0.0.0" {
				v4WildcardPorts[strings.TrimSpace(b.HostPort)] = true
			}
		}
		for _, b := range bindings {
			hpStr := strings.TrimSpace(b.HostPort)
			hp, err := strconv.Atoi(hpStr)
			if err != nil || hp <= 0 || hp > 65535 {
				continue
			}
			hostIP := strings.TrimSpace(b.HostIP)
			// Skip redundant IPv6 wildcard only when IPv4 wildcard binds the SAME host port.
			if hostIP == "::" && v4WildcardPorts[hpStr] {
				continue
			}
			if proto != "tcp" {
				meta.HasNonTCP = true
			}

			var composeLine string
			switch {
			case hostIP != "" && hostIP != "0.0.0.0" && hostIP != "::":
				composeLine = fmt.Sprintf("%s:%d:%d", hostIP, hp, cPort)
			default:
				composeLine = fmt.Sprintf("%d:%d", hp, cPort)
			}
			if proto != "tcp" {
				composeLine += "/" + proto
			}
			if !seenCompose[composeLine] {
				seenCompose[composeLine] = true
				meta.ComposeLines = append(meta.ComposeLines, composeLine)
			}

			if proto != "tcp" {
				continue
			}
			scope := "public"
			if hostIP != "" && hostIP != "0.0.0.0" && hostIP != "::" {
				if isCGNATIP(hostIP) {
					scope = "mesh"
				} else {
					meta.HasSpecificHostIP = true
				}
			}
			sig := fmt.Sprintf("%s:%d:%d", scope, hp, cPort)
			if !seenSingle[sig] {
				seenSingle[sig] = true
				mappings = append(mappings, PortMapping{
					Host:      hp,
					Container: cPort,
					BindScope: scope,
				})
			}
		}
	}
	return mappings, meta
}

var _, cgnatNet, _ = net.ParseCIDR("100.64.0.0/10")

func isCGNATIP(raw string) bool {
	ip := net.ParseIP(strings.TrimSpace(raw))
	return ip != nil && cgnatNet != nil && cgnatNet.Contains(ip)
}

func extractAdoptedMounts(c dockerInspectContainer) (volumes []string, namedVolumes []string, anonVolumes []string, tmpfs []string) {
	seenVol := map[string]bool{}
	seenNamed := map[string]bool{}
	for _, m := range c.Mounts {
		dst := strings.TrimSpace(m.Destination)
		if dst == "" || isIgnoredInternalMount(dst) {
			continue
		}
		switch m.Type {
		case "tmpfs":
			tmpfs = append(tmpfs, dst)
		case "bind":
			src := strings.TrimSpace(m.Source)
			if src == "" {
				continue
			}
			spec := src + ":" + dst
			if !m.RW {
				spec += ":ro"
			}
			if !seenVol[spec] {
				seenVol[spec] = true
				volumes = append(volumes, spec)
			}
		case "volume":
			vname := strings.TrimSpace(m.Name)
			if vname == "" {
				vname = path.Base(strings.TrimSpace(m.Source))
			}
			if vname == "" || vname == "." {
				continue
			}
			if hex64Re.MatchString(vname) {
				anonVolumes = append(anonVolumes, vname[:12]+" -> "+dst)
			}
			spec := vname + ":" + dst
			if !m.RW {
				spec += ":ro"
			}
			if !seenVol[spec] {
				seenVol[spec] = true
				volumes = append(volumes, spec)
			}
			if !seenNamed[vname] {
				seenNamed[vname] = true
				namedVolumes = append(namedVolumes, vname)
			}
		}
	}
	return volumes, namedVolumes, anonVolumes, tmpfs
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func detectSingleContainerPromoteReasons(c dockerInspectContainer, baseImg *dockerInspectImage, portMeta adoptedPortAnalysis, tmpfs []string, hasMultilineEnv bool) []string {
	var reasons []string
	if hasMultilineEnv {
		reasons = append(reasons, "环境变量包含多行值，需使用 Compose YAML 完整保留")
	}
	if baseImg != nil {
		if !equalStringSlices(c.Config.Entrypoint, baseImg.Config.Entrypoint) {
			reasons = append(reasons, "覆盖了镜像默认 Entrypoint 启动入口")
		}
		if !equalStringSlices(c.Config.Cmd, baseImg.Config.Cmd) {
			reasons = append(reasons, "自定义了容器启动命令 Cmd")
		}
		if strings.TrimSpace(c.Config.WorkingDir) != strings.TrimSpace(baseImg.Config.WorkingDir) {
			reasons = append(reasons, fmt.Sprintf("修改了工作目录（%s）", c.Config.WorkingDir))
		}
	} else if len(c.Config.Entrypoint) > 0 || len(c.Config.Cmd) > 0 || strings.TrimSpace(c.Config.WorkingDir) != "" {
		reasons = append(reasons, "未获取到本地镜像基线，需保留原容器启动命令参数")
	}

	nm := strings.TrimSpace(c.HostConfig.NetworkMode)
	if nm != "" && nm != "default" && nm != "bridge" {
		reasons = append(reasons, fmt.Sprintf("使用了非默认网络模式（%s）", nm))
	} else {
		for netName := range c.NetworkSettings.Networks {
			if netName != "" && netName != "bridge" && netName != "host" && netName != "none" {
				reasons = append(reasons, fmt.Sprintf("加入了自定义 Docker 网络（%s）", netName))
				break
			}
		}
	}

	if c.HostConfig.Privileged {
		reasons = append(reasons, "启用了特权模式（privileged）")
	}
	if len(c.HostConfig.CapAdd) > 0 {
		reasons = append(reasons, fmt.Sprintf("添加了内核能力（%s）", strings.Join(c.HostConfig.CapAdd, ",")))
	}
	if len(c.HostConfig.Devices) > 0 {
		reasons = append(reasons, "挂载了宿主机设备（devices）")
	}
	if len(c.HostConfig.ExtraHosts) > 0 {
		reasons = append(reasons, "配置了额外主机名解析（extra_hosts）")
	}
	if portMeta.HasSpecificHostIP {
		reasons = append(reasons, "存在指定监听 IP 的端口绑定（如 127.0.0.1），需在 Compose 中精确保留以防意外公网暴露")
	}
	if portMeta.HasNonTCP {
		reasons = append(reasons, "存在 UDP / 非 TCP 端口映射")
	}
	if len(tmpfs) > 0 {
		reasons = append(reasons, "使用了 tmpfs 内存挂载")
	}
	if c.HostConfig.ShmSize > 64*1024*1024 {
		reasons = append(reasons, "调整了共享内存上限（shm_size）")
	}
	return reasons
}

type adoptedComposeFile struct {
	Services map[string]adoptedComposeService `yaml:"services"`
	Volumes  map[string]adoptedExternalRef    `yaml:"volumes,omitempty"`
	Networks map[string]adoptedExternalRef    `yaml:"networks,omitempty"`
}

type adoptedExternalRef struct {
	External bool `yaml:"external"`
}

type adoptedComposeService struct {
	Image         string            `yaml:"image"`
	ContainerName string            `yaml:"container_name,omitempty"`
	Restart       string            `yaml:"restart,omitempty"`
	NetworkMode   string            `yaml:"network_mode,omitempty"`
	Networks      []string          `yaml:"networks,omitempty"`
	Ports         []string          `yaml:"ports,omitempty"`
	Environment   map[string]string `yaml:"environment,omitempty"`
	Volumes       []string          `yaml:"volumes,omitempty"`
	Tmpfs         []string          `yaml:"tmpfs,omitempty"`
	Entrypoint    []string          `yaml:"entrypoint,omitempty"`
	Command       []string          `yaml:"command,omitempty"`
	WorkingDir    string            `yaml:"working_dir,omitempty"`
	Privileged    bool              `yaml:"privileged,omitempty"`
	CapAdd        []string          `yaml:"cap_add,omitempty"`
	ExtraHosts    []string          `yaml:"extra_hosts,omitempty"`
	Devices       []string          `yaml:"devices,omitempty"`
	ShmSize       string            `yaml:"shm_size,omitempty"`
}

func isDefaultComposeContainerName(cName, proj, svc string) bool {
	if proj == "" || svc == "" {
		return false
	}
	// Docker Compose v2 uses "<proj>-<svc>-<idx>" (and v1 uses "_").
	return strings.HasPrefix(cName, proj+"-"+svc+"-") || strings.HasPrefix(cName, proj+"_"+svc+"_")
}

func sanitizeComposeServiceKey(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	res := strings.Trim(b.String(), "-_.")
	if res == "" {
		return "app"
	}
	return res
}

func buildAdoptedComposeYAML(containers []dockerInspectContainer, targetID string, imagesByID map[string]*dockerInspectImage, composeProj string) (string, []string, error) {
	doc := adoptedComposeFile{
		Services: map[string]adoptedComposeService{},
	}
	extVolumes := map[string]adoptedExternalRef{}
	extNetworks := map[string]adoptedExternalRef{}
	var warns []string

	// Sort deterministically by service name, then container name.
	ordered := append([]dockerInspectContainer(nil), containers...)
	sort.Slice(ordered, func(i, j int) bool {
		si := ordered[i].Config.Labels["com.docker.compose.service"]
		sj := ordered[j].Config.Labels["com.docker.compose.service"]
		if si != sj {
			return si < sj
		}
		return ordered[i].Name < ordered[j].Name
	})

	usedSvcNames := map[string]int{}
	for _, c := range ordered {
		cName := strings.TrimPrefix(strings.TrimSpace(c.Name), "/")
		svcRaw := strings.TrimSpace(c.Config.Labels["com.docker.compose.service"])
		if svcRaw == "" {
			svcRaw = cName
		}
		svcKey := sanitizeComposeServiceKey(svcRaw)
		if count := usedSvcNames[svcKey]; count > 0 {
			usedSvcNames[svcKey] = count + 1
			svcKey = fmt.Sprintf("%s-%d", svcKey, count+1)
		} else {
			usedSvcNames[svcKey] = 1
		}

		imgPtr := imagesByID[strings.TrimSpace(c.Image)]
		imgRef, _ := resolveAdoptedImageRef(c.Config.Image, c.Image, imgPtr)
		_, portMeta := extractAdoptedPorts(c)
		vols, namedVols, _, tmpfs := extractAdoptedMounts(c)
		for _, nv := range namedVols {
			extVolumes[nv] = adoptedExternalRef{External: true}
		}

		// Preserve all custom env vars; in Compose keep empty string values too if overridden.
		envs := extractComposeEnv(c.Config.Env, imgPtr)

		svc := adoptedComposeService{
			Image:       imgRef,
			Ports:       portMeta.ComposeLines,
			Environment: envs,
			Volumes:     vols,
			Tmpfs:       tmpfs,
			Privileged:  c.HostConfig.Privileged,
			CapAdd:      c.HostConfig.CapAdd,
			ExtraHosts:  c.HostConfig.ExtraHosts,
		}
		if c.HostConfig.ShmSize > 64*1024*1024 {
			svc.ShmSize = fmt.Sprintf("%d", c.HostConfig.ShmSize)
		}
		for _, d := range c.HostConfig.Devices {
			if d.PathOnHost == "" || d.PathInContainer == "" {
				continue
			}
			line := d.PathOnHost + ":" + d.PathInContainer
			if d.CgroupPermissions != "" && d.CgroupPermissions != "rwm" {
				line += ":" + d.CgroupPermissions
			}
			svc.Devices = append(svc.Devices, line)
		}

		// Preserve explicit container_name for standalone containers or explicit Compose container names.
		if cName != "" && (composeProj == "" || !isDefaultComposeContainerName(cName, composeProj, svcRaw)) {
			svc.ContainerName = cName
		}

		switch strings.TrimSpace(c.HostConfig.RestartPolicy.Name) {
		case "", "no":
			svc.Restart = "unless-stopped"
		case "on-failure":
			if c.HostConfig.RestartPolicy.MaximumRetryCount > 0 {
				svc.Restart = fmt.Sprintf("on-failure:%d", c.HostConfig.RestartPolicy.MaximumRetryCount)
			} else {
				svc.Restart = "on-failure"
			}
		default:
			svc.Restart = c.HostConfig.RestartPolicy.Name
		}

		if imgPtr != nil {
			if !equalStringSlices(c.Config.Entrypoint, imgPtr.Config.Entrypoint) && len(c.Config.Entrypoint) > 0 {
				svc.Entrypoint = c.Config.Entrypoint
			}
			if !equalStringSlices(c.Config.Cmd, imgPtr.Config.Cmd) && len(c.Config.Cmd) > 0 {
				svc.Command = c.Config.Cmd
			}
			if strings.TrimSpace(c.Config.WorkingDir) != strings.TrimSpace(imgPtr.Config.WorkingDir) && strings.TrimSpace(c.Config.WorkingDir) != "" {
				svc.WorkingDir = c.Config.WorkingDir
			}
		} else {
			if len(c.Config.Entrypoint) > 0 {
				svc.Entrypoint = c.Config.Entrypoint
			}
			if len(c.Config.Cmd) > 0 {
				svc.Command = c.Config.Cmd
			}
			if strings.TrimSpace(c.Config.WorkingDir) != "" {
				svc.WorkingDir = c.Config.WorkingDir
			}
		}

		// Networking: host / none / container:... use network_mode; custom external networks
		// declare top-level networks with external: true; old project_default is skipped so
		// the new watchman-<appID>_default bridge links sibling services naturally.
		nm := strings.TrimSpace(c.HostConfig.NetworkMode)
		if nm == "host" || nm == "none" || strings.HasPrefix(nm, "container:") {
			svc.NetworkMode = nm
		} else {
			projDefault := ""
			if composeProj != "" {
				projDefault = composeProj + "_default"
			}
			var netList []string
			for netName := range c.NetworkSettings.Networks {
				if netName == "" || netName == "bridge" || netName == "host" || netName == "none" || netName == projDefault {
					continue
				}
				netList = append(netList, netName)
				extNetworks[netName] = adoptedExternalRef{External: true}
			}
			sort.Strings(netList)
			if len(netList) > 0 {
				svc.Networks = netList
			}
		}

		doc.Services[svcKey] = svc
	}

	if len(extVolumes) > 0 {
		doc.Volumes = extVolumes
	}
	if len(extNetworks) > 0 {
		doc.Networks = extNetworks
	}

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return "", nil, err
	}
	return string(out), warns, nil
}

func extractComposeEnv(containerEnv []string, baseImg *dockerInspectImage) map[string]string {
	out := map[string]string{}
	var imgEnv map[string]string
	if baseImg != nil {
		imgEnv = parseEnvSlice(baseImg.Config.Env)
	}
	for _, entry := range containerEnv {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(k) == "" {
			continue
		}
		if imgEnv != nil {
			if iv, exists := imgEnv[k]; exists && iv == v {
				continue
			}
		} else if k == "PATH" {
			continue
		}
		if k == "PATH" && imgEnv == nil {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
