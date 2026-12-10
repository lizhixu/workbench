package apps

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"watchman/server/internal/rpc"
)

// composeNetworksYAML is the slice of a Compose file needed to know which
// networks the stack expects to be managed from outside Docker Compose.
type composeNetworksYAML struct {
	Networks map[string]composeNetworkDecl `yaml:"networks"`
}

type composeNetworkDecl struct {
	// External is either a bool or the legacy mapping form
	// (`external: {name: dnsmng-net}`), hence `any`.
	External any    `yaml:"external"`
	Name     string `yaml:"name"`
}

// Compose interpolates ${VAR} itself; a literal Docker name must never contain
// one, and it must also be a name `docker network` accepts.
var externalNetworkNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func validExternalNetworkName(name string) bool {
	return !strings.Contains(name, "$") && externalNetworkNameRE.MatchString(name)
}

// composeExternalNetworkName reports the Docker network name a declaration
// refers to when it is external, and whether it is external at all. The Docker
// name is `name:` when set, otherwise the declaration key.
func composeExternalNetworkName(key string, decl composeNetworkDecl) (string, bool) {
	name := strings.TrimSpace(decl.Name)
	external := false
	switch v := decl.External.(type) {
	case bool:
		external = v
	case map[string]any:
		// Legacy `external: {name: X}`; any mapping form means external.
		external = true
		if n, ok := v["name"].(string); ok && strings.TrimSpace(n) != "" {
			name = strings.TrimSpace(n)
		}
	case string:
		external = strings.EqualFold(strings.TrimSpace(v), "true")
	}
	if !external {
		return "", false
	}
	if name == "" {
		name = strings.TrimSpace(key)
	}
	if name == "" {
		return "", false
	}
	return name, true
}

// externalComposeNetworks lists the external network names a Compose file
// declares, deduplicated and sorted for deterministic scripts. A parse failure
// yields nil: the probe is a convenience step, and a stack whose YAML the
// server cannot read is left for `docker compose` itself to reject.
func externalComposeNetworks(content string) []string {
	if strings.TrimSpace(content) == "" {
		return nil
	}
	var cf composeNetworksYAML
	if err := yaml.Unmarshal([]byte(content), &cf); err != nil {
		return nil
	}
	seen := make(map[string]bool, len(cf.Networks))
	var out []string
	for key, decl := range cf.Networks {
		name, ok := composeExternalNetworkName(key, decl)
		if !ok || !validExternalNetworkName(name) || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ensureExternalNetworksScript creates the external networks the stack
// declares that the host does not have yet. Compose refuses to start when an
// `external: true` network is missing ("network X declared as external, but
// could not be found"), which is the normal situation for a stack adopted from
// another orchestrator (Dokploy's dokploy-network lives only on the host that
// orchestrator ran on) and for a migration to a fresh host. Creation is
// idempotent and race tolerant: an existing network is left untouched, and a
// concurrent creator winning the race is accepted as success.
func ensureExternalNetworksScript(nets []string) string {
	if len(nets) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("set -e\n")
	b.WriteString("docker version --format '{{.Server.Version}}' >/dev/null 2>&1 || { echo 'Docker 不可用' >&2; exit 1; }\n")
	b.WriteString("for N in " + quoteList(nets) + "; do\n")
	b.WriteString("  if docker network inspect -- \"$N\" >/dev/null 2>&1; then continue; fi\n")
	b.WriteString("  if docker network create -- \"$N\" >/dev/null 2>&1; then echo \"已创建缺失的外部网络 $N\"; continue; fi\n")
	b.WriteString("  docker network inspect -- \"$N\" >/dev/null 2>&1 && continue\n")
	b.WriteString("  echo \"创建外部网络失败: $N\" >&2; exit 1\n")
	b.WriteString("done\n")
	return b.String()
}

// ensureExternalNetworks provisions the external networks declared in
// composeContent on the agent behind hub.
func (e *Engine) ensureExternalNetworks(ctx context.Context, hub *rpc.Hub, composeContent, execTag string, logBuf *logBuffer) error {
	nets := externalComposeNetworks(composeContent)
	if len(nets) == 0 {
		return nil
	}
	logBuf.WriteString(fmt.Sprintf("$ 确保外部网络存在: %s\n", strings.Join(nets, " ")))
	res, err := execOnAgent(ctx, hub, execTag, ensureExternalNetworksScript(nets), 60, deployStallSec, logBuf)
	if err != nil {
		return fmt.Errorf("准备外部网络失败: %v", err)
	}
	if res.GetExitCode() != 0 {
		return fmt.Errorf("准备外部网络失败 (exit %d)", res.GetExitCode())
	}
	return nil
}

// ensureExternalNetworksFromFile is ensureExternalNetworks for stacks whose
// Compose file only exists on the host (git-sourced compose builds): the file is
// read back and parsed here rather than duplicated in the record.
func (e *Engine) ensureExternalNetworksFromFile(ctx context.Context, hub *rpc.Hub, workDir, composeFile, execTag string, logBuf *logBuffer) error {
	readCmd := fmt.Sprintf("cat %s", shellQuote(composeFile))
	if workDir != "" {
		readCmd = fmt.Sprintf("cd %s && cat %s", shellQuote(workDir), shellQuote(composeFile))
	}
	res, err := execOnAgent(ctx, hub, execTag, readCmd, 30, deployStallSec, nil)
	if err != nil || res.GetExitCode() != 0 {
		// The subsequent `compose up` reports the real reason (missing file,
		// broken YAML); failing here would only obscure it.
		e.log.Warn("read compose file for external network check failed", "file", composeFile, "err", firstErr(err, res))
		return nil
	}
	return e.ensureExternalNetworks(ctx, hub, string(res.GetStdout()), execTag+"-ensure", logBuf)
}
