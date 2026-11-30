package apps

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"watchman/proto/agentpb"
	"watchman/server/internal/rpc"
)

func TestInspectContainerStandardSingleContainer(t *testing.T) {
	store := newTestStore(t)
	h := NewAppHandlers(nil, store, nil)
	h.SetContainerInspector(func(_ context.Context, hostID, container string) (string, error) {
		return `===WATCHMAN_CONTAINER===
[{
  "Id": "1122334455667788",
  "Name": "/my-redis",
  "Image": "sha256:abc",
  "Config": {
    "Image": "redis:7-alpine",
    "Env": [
      "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
      "REDIS_VERSION=7.2.4",
      "REDIS_PASSWORD=secret-pass",
      "CUSTOM_EMPTY="
    ],
    "Cmd": ["redis-server"],
    "Entrypoint": ["docker-entrypoint.sh"],
    "WorkingDir": "/data"
  },
  "HostConfig": {
    "NetworkMode": "bridge",
    "RestartPolicy": {"Name": "unless-stopped"},
    "PortBindings": {
      "6379/tcp": [
        {"HostIp": "0.0.0.0", "HostPort": "6379"},
        {"HostIp": "::", "HostPort": "6379"}
      ]
    }
  },
  "NetworkSettings": {
    "Networks": {"bridge": {}}
  },
  "Mounts": [
    {"Type": "bind", "Source": "/opt/redis/data", "Destination": "/data", "RW": true},
    {"Type": "bind", "Source": "/etc/localtime", "Destination": "/etc/localtime", "RW": false},
    {"Type": "volume", "Name": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "Source": "/var/lib/docker/volumes/xxx/_data", "Destination": "/tmpdata", "RW": true}
  ],
  "State": {"Status": "running", "Running": true}
}]
===WATCHMAN_IMAGE===
[{
  "Id": "sha256:abc",
  "RepoTags": ["redis:7-alpine"],
  "Config": {
    "Env": [
      "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
      "REDIS_VERSION=7.2.4"
    ],
    "Cmd": ["redis-server"],
    "Entrypoint": ["docker-entrypoint.sh"],
    "WorkingDir": "/data"
  }
}]`, nil
	})
	probeLimiter = newProbeRateLimiter(30, time.Minute)

	w := callInspect(t, h, h.inspectContainer, "operator", "op", `{"host_id":"h1","container":"my-redis"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var env struct {
		Data  *ContainerAdoptPlan `json:"data"`
		Error string              `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Error != "" || env.Data == nil {
		t.Fatalf("unexpected error=%q data=%v", env.Error, env.Data)
	}
	p := env.Data
	if p.RecommendedSourceType != "image" {
		t.Errorf("recommended_source_type = %q, want image (reasons=%v)", p.RecommendedSourceType, p.PromotionReasons)
	}
	if p.Image != "redis:7-alpine" || p.ContainerName != "my-redis" || p.AdoptContainer != "my-redis" {
		t.Errorf("unexpected identity fields: %+v", p)
	}
	if len(p.Ports) != 1 || p.Ports[0].Host != 6379 || p.Ports[0].Container != 6379 {
		t.Errorf("ports = %+v, want single deduplicated 6379:6379", p.Ports)
	}
	// Image defaults (PATH, REDIS_VERSION) must be subtracted, empty skipped with warning.
	if len(p.EnvVars) != 1 || p.EnvVars["REDIS_PASSWORD"] != "secret-pass" {
		t.Errorf("env_vars = %+v, want only REDIS_PASSWORD", p.EnvVars)
	}
	if len(p.Volumes) != 2 {
		t.Errorf("volumes = %+v, want /opt/redis/data:/data + preserved anonymous volume", p.Volumes)
	}
	joinedWarns := strings.Join(p.Warnings, "\n")
	if !strings.Contains(joinedWarns, "匿名卷") || !strings.Contains(joinedWarns, "CUSTOM_EMPTY") || !strings.Contains(joinedWarns, "密钥") {
		t.Errorf("expected anonymous/empty/secret warnings, got %v", p.Warnings)
	}
}

func TestInspectContainerPromotesAdvancedFlagsAndComposeStack(t *testing.T) {
	store := newTestStore(t)
	h := NewAppHandlers(nil, store, nil)

	// 1. Standalone container with custom Cmd, 127.0.0.1 loopback bind, and custom network -> raw_compose
	h.SetContainerInspector(func(_ context.Context, hostID, container string) (string, error) {
		return `===WATCHMAN_CONTAINER===
[{
  "Id": "aaa111222333",
  "Name": "/clewdr",
  "Image": "sha256:def",
  "Config": {
    "Image": "ghcr.io/xerxes-2/clewdr:latest",
    "Env": ["PORT=8484"],
    "Cmd": ["--serve", "--port=8484"],
    "Entrypoint": ["/app/clewdr"],
    "WorkingDir": "/app"
  },
  "HostConfig": {
    "NetworkMode": "my-custom-net",
    "Privileged": false,
    "RestartPolicy": {"Name": "always"},
    "PortBindings": {
      "8484/tcp": [{"HostIp": "127.0.0.1", "HostPort": "8484"}]
    }
  },
  "NetworkSettings": {
    "Networks": {"my-custom-net": {}}
  },
  "Mounts": [
    {"Type": "volume", "Name": "clewdr_data", "Source": "/var/lib/docker/volumes/clewdr_data/_data", "Destination": "/app/data", "RW": true}
  ],
  "State": {"Status": "running", "Running": true}
}]
===WATCHMAN_IMAGE===
[{
  "Id": "sha256:def",
  "RepoTags": ["ghcr.io/xerxes-2/clewdr:latest"],
  "Config": {
    "Env": [],
    "Cmd": [],
    "Entrypoint": ["/app/clewdr"],
    "WorkingDir": "/app"
  }
}]`, nil
	})
	probeLimiter = newProbeRateLimiter(30, time.Minute)

	w := callInspect(t, h, h.inspectContainer, "admin", "alice", `{"host_id":"h1","container":"clewdr"}`)
	var res struct {
		Data *ContainerAdoptPlan `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	p := res.Data
	if p == nil || p.RecommendedSourceType != "raw_compose" {
		t.Fatalf("want raw_compose promotion, got %+v", p)
	}
	if p.AdoptComposeProject != "" || p.AdoptContainer != "clewdr" {
		t.Errorf("unexpected adopt tags: proj=%q container=%q", p.AdoptComposeProject, p.AdoptContainer)
	}
	var doc adoptedComposeFile
	if err := yaml.Unmarshal([]byte(p.ComposeContent), &doc); err != nil {
		t.Fatalf("invalid synthesized yaml: %v\n%s", err, p.ComposeContent)
	}
	svc, ok := doc.Services["clewdr"]
	if !ok {
		t.Fatalf("missing clewdr service in %+v", doc.Services)
	}
	if svc.ContainerName != "clewdr" {
		t.Errorf("container_name = %q, want clewdr", svc.ContainerName)
	}
	if len(svc.Ports) != 1 || svc.Ports[0] != "127.0.0.1:8484:8484" {
		t.Errorf("loopback bind was not preserved: %v", svc.Ports)
	}
	if len(svc.Command) != 2 || svc.Command[0] != "--serve" {
		t.Errorf("command = %v, want custom Cmd preserved", svc.Command)
	}
	if !doc.Volumes["clewdr_data"].External {
		t.Errorf("named volume clewdr_data must be external: true, got %+v", doc.Volumes)
	}
	if !doc.Networks["my-custom-net"].External {
		t.Errorf("custom network my-custom-net must be external: true, got %+v", doc.Networks)
	}

	// 2. External Compose stack
	h.SetContainerInspector(func(_ context.Context, hostID, container string) (string, error) {
		return `===WATCHMAN_CONTAINER===
[{
  "Id": "c1",
  "Name": "/myblog-web-1",
  "Config": {"Image": "nginx:alpine", "Labels": {"com.docker.compose.project": "myblog", "com.docker.compose.service": "web"}},
  "HostConfig": {"PortBindings": {"80/tcp": [{"HostIp": "0.0.0.0", "HostPort": "8080"}]}},
  "NetworkSettings": {"Networks": {"myblog_default": {}}},
  "Mounts": [],
  "State": {"Status": "running", "Running": true}
}]
===WATCHMAN_PROJECT===
[
  {
    "Id": "c1",
    "Name": "/myblog-web-1",
    "Config": {"Image": "nginx:alpine", "Labels": {"com.docker.compose.project": "myblog", "com.docker.compose.service": "web"}},
    "HostConfig": {"PortBindings": {"80/tcp": [{"HostIp": "0.0.0.0", "HostPort": "8080"}]}},
    "NetworkSettings": {"Networks": {"myblog_default": {}}},
    "Mounts": [],
    "State": {"Status": "running", "Running": true}
  },
  {
    "Id": "c2",
    "Name": "/myblog-db-1",
    "Config": {"Image": "postgres:16", "Env": ["POSTGRES_PASSWORD=pw"], "Labels": {"com.docker.compose.project": "myblog", "com.docker.compose.service": "db"}},
    "HostConfig": {},
    "NetworkSettings": {"Networks": {"myblog_default": {}}},
    "Mounts": [{"Type": "volume", "Name": "myblog_pgdata", "Destination": "/var/lib/postgresql/data", "RW": true}],
    "State": {"Status": "running", "Running": true}
  }
]`, nil
	})
	w = callInspect(t, h, h.inspectContainer, "admin", "alice", `{"host_id":"h1","container":"myblog-web-1"}`)
	res.Data = nil
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	p = res.Data
	if p == nil || p.AdoptComposeProject != "myblog" || p.ComposeServicesCount != 2 || p.RecommendedSourceType != "raw_compose" {
		t.Fatalf("unexpected compose adopt plan: %+v", p)
	}
	var doc2 adoptedComposeFile
	if err := yaml.Unmarshal([]byte(p.ComposeContent), &doc2); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc2.Services["web"]; !ok {
		t.Fatalf("missing web service")
	}
	if _, ok := doc2.Services["db"]; !ok {
		t.Fatalf("missing db service")
	}
	// Old project default network must not be declared external; existing named volume must be external.
	if _, hasOldDefault := doc2.Networks["myblog_default"]; hasOldDefault {
		t.Errorf("myblog_default should be dropped so new watchman stack uses its own default bridge")
	}
	if !doc2.Volumes["myblog_pgdata"].External {
		t.Errorf("expected myblog_pgdata external: true")
	}
}

func TestInspectContainerAlreadyManagedAndRBAC(t *testing.T) {
	store := newTestStore(t)
	if err := store.PutApp(&Application{ID: "app_123", Name: "ExistingNginx", HostID: "h1", SourceType: "image"}); err != nil {
		t.Fatal(err)
	}
	h := NewAppHandlers(nil, store, nil)
	h.SetContainerInspector(func(_ context.Context, hostID, container string) (string, error) {
		return `===WATCHMAN_CONTAINER===
[{
  "Id": "999",
  "Name": "/existing-nginx",
  "Config": {"Image": "nginx:alpine", "Labels": {"watchman.app": "app_123"}},
  "HostConfig": {},
  "NetworkSettings": {"Networks": {}},
  "Mounts": [],
  "State": {"Status": "running", "Running": true}
}]`, nil
	})
	probeLimiter = newProbeRateLimiter(30, time.Minute)

	// Viewer must be rejected before probing.
	vw := callInspect(t, h, h.inspectContainer, "viewer", "mallory", `{"host_id":"h1","container":"existing-nginx"}`)
	if vw.Code != http.StatusForbidden {
		t.Fatalf("viewer status = %d, want 403", vw.Code)
	}

	w := callInspect(t, h, h.inspectContainer, "operator", "op", `{"host_id":"h1","container":"existing-nginx"}`)
	var res struct {
		Data *ContainerAdoptPlan `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Data == nil || res.Data.AlreadyManagedAppID != "app_123" || res.Data.AlreadyManagedAppName != "ExistingNginx" {
		t.Fatalf("expected already managed info, got %+v", res.Data)
	}
}

func TestAdoptSingleContainerRenamedStopsOldAndRollsBack(t *testing.T) {
	e, store, fake := newPreflightTestEnv(t,
		"old-mysql 0.0.0.0:3306->3306/tcp\n", errors.New("agent exec timeout"))
	app := &Application{
		ID:             "app_adopt1",
		Name:           "NewMySQL",
		HostID:         "h1",
		SourceType:     "image",
		Image:          "mysql:8.0",
		ContainerName:  "new-mysql",
		AdoptContainer: "old-mysql",
		Ports:          []PortMapping{{Host: 3306, Container: 3306}},
	}
	if err := store.PutApp(app); err != nil {
		t.Fatal(err)
	}

	dep, err := e.StartDeployment(app, "create", "tester")
	if err != nil {
		t.Fatal(err)
	}
	got := waitDeploymentTerminal(t, e, store, app.ID, dep.ID)
	if got.Status != DeployFailed {
		t.Fatalf("status = %q, want failed", got.Status)
	}
	if fake.indexOf("docker stop -t 30 'old-mysql'") < 0 {
		t.Fatalf("adopted source container was not stopped first; cmds=%v", fake.commands())
	}
	if fake.indexOf("docker start 'old-mysql'") < 0 {
		t.Fatalf("adopted source container was not restarted after rollback; cmds=%v", fake.commands())
	}
}

func TestAdoptComposeQuiesceAndRollbackOnUpFailure(t *testing.T) {
	e, store, _ := newUpgradeTestEnv(t)
	var mu sync.Mutex
	var cmds []string
	prev := execOnAgent
	execOnAgent = func(_ context.Context, _ *rpc.Hub, _, command string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
		mu.Lock()
		cmds = append(cmds, command)
		mu.Unlock()
		switch {
		case strings.HasPrefix(command, "docker ps -a --filter 'label=com.docker.compose.project=myblog'"):
			return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte("c1|myblog-web-1|running|\n")}, nil
		case strings.HasPrefix(command, "docker compose ") && strings.Contains(command, " up -d "):
			return &agentpb.ExecResult{ExitCode: 1, Stderr: []byte("boom")}, nil
		default:
			return &agentpb.ExecResult{ExitCode: 0}, nil
		}
	}
	t.Cleanup(func() { execOnAgent = prev })

	app := &Application{
		ID:                  "app_adopt_cmp",
		Name:                "MyBlog",
		HostID:              "h1",
		SourceType:          "raw_compose",
		ComposeContent:      "services:\n  web:\n    image: nginx:alpine\n",
		AdoptComposeProject: "myblog",
		AdoptContainer:      "myblog-web-1",
	}
	if err := store.PutApp(app); err != nil {
		t.Fatal(err)
	}

	dep, err := e.StartDeployment(app, "create", "tester")
	if err != nil {
		t.Fatal(err)
	}
	got := waitDeploymentTerminal(t, e, store, app.ID, dep.ID)
	if got.Status != DeployFailed {
		t.Fatalf("status = %q, want failed (log=%s)", got.Status, got.BuildLog)
	}
	if !strings.Contains(got.Error, "原容器已恢复运行") {
		t.Errorf("error = %q, want restore confirmation", got.Error)
	}

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(cmds, "\n")
	if !strings.Contains(joined, "docker stop -t 30 'myblog-web-1'") {
		t.Errorf("missing stop of adopted compose container; cmds:\n%s", joined)
	}
	if !strings.Contains(joined, "docker rename 'c1' 'myblog-web-1-prev'") {
		t.Errorf("missing rename park of adopted compose container; cmds:\n%s", joined)
	}
	if !strings.Contains(joined, "docker compose -f '/var/lib/watchman/apps/app_adopt_cmp/compose.yaml' -p 'watchman-app_adopt_cmp' down") {
		t.Errorf("missing safe compose down (without -v) during rollback; cmds:\n%s", joined)
	}
	if !strings.Contains(joined, "docker rename 'c1' 'myblog-web-1'; docker start 'c1'") {
		t.Errorf("missing restore rename+start during rollback; cmds:\n%s", joined)
	}
}

func TestInspectContainerReviewEdgeCases(t *testing.T) {
	store := newTestStore(t)
	h := NewAppHandlers(nil, store, nil)

	// 1. Dual-stack multiple host ports on same container port + multiline env -> Compose promotion, both ports kept.
	h.SetContainerInspector(func(_ context.Context, hostID, container string) (string, error) {
		return `===WATCHMAN_CONTAINER===
[{
  "Id": "m1",
  "Name": "/edge-app",
  "Image": "sha256:img1",
  "Config": {
    "Image": "node:20-alpine",
    "Env": ["CERT_PEM=line1\nline2", "NODE_ENV=production"],
    "Cmd": ["node"],
    "Entrypoint": ["docker-entrypoint.sh"],
    "WorkingDir": "/app"
  },
  "HostConfig": {
    "NetworkMode": "bridge",
    "PortBindings": {
      "80/tcp": [
        {"HostIp": "0.0.0.0", "HostPort": "8080"},
        {"HostIp": "::", "HostPort": "8081"}
      ]
    }
  },
  "NetworkSettings": {"Networks": {"bridge": {}}},
  "Mounts": [],
  "State": {"Status": "running", "Running": true}
}]
===WATCHMAN_IMAGE===
[{
  "Id": "sha256:img1",
  "RepoTags": ["node:20-alpine"],
  "Config": {"Env": [], "Cmd": ["node"], "Entrypoint": ["docker-entrypoint.sh"], "WorkingDir": "/app"}
}]`, nil
	})
	probeLimiter = newProbeRateLimiter(30, time.Minute)
	w := callInspect(t, h, h.inspectContainer, "admin", "alice", `{"host_id":"h1","container":"edge-app"}`)
	var res struct {
		Data *ContainerAdoptPlan `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	p := res.Data
	if p == nil || p.RecommendedSourceType != "raw_compose" {
		t.Fatalf("multiline env should promote to raw_compose, got %+v", p)
	}
	if len(p.Ports) != 2 || p.Ports[0].Host != 8080 || p.Ports[1].Host != 8081 {
		t.Fatalf("expected both distinct host ports (8080, 8081), got %+v", p.Ports)
	}

	// 2. External Compose project coincidentally named "watchman-blog" + multi-image sibling diffing.
	h.SetContainerInspector(func(_ context.Context, hostID, container string) (string, error) {
		return `===WATCHMAN_CONTAINER===
[{
  "Id": "w1",
  "Name": "/watchman-blog-web-1",
  "Image": "sha256:webimg",
  "Config": {"Image": "nginx:alpine", "Labels": {"com.docker.compose.project": "watchman-blog", "com.docker.compose.service": "web"}},
  "HostConfig": {},
  "NetworkSettings": {"Networks": {"watchman-blog_default": {}}},
  "Mounts": [],
  "State": {"Status": "running", "Running": true}
}]
===WATCHMAN_PROJECT===
[
  {
    "Id": "w1",
    "Name": "/watchman-blog-web-1",
    "Image": "sha256:webimg",
    "Config": {"Image": "nginx:alpine", "Env": ["PATH=/bin"], "Cmd": ["nginx"], "Labels": {"com.docker.compose.project": "watchman-blog", "com.docker.compose.service": "web"}},
    "HostConfig": {},
    "NetworkSettings": {"Networks": {"watchman-blog_default": {}}},
    "Mounts": [],
    "State": {"Status": "running", "Running": true}
  },
  {
    "Id": "w2",
    "Name": "/watchman-blog-db-1",
    "Image": "sha256:dbimg",
    "Config": {"Image": "postgres:16", "Env": ["GOSU_VERSION=1.17", "POSTGRES_PASSWORD=secret"], "Cmd": ["postgres"], "Entrypoint": ["docker-entrypoint.sh"], "Labels": {"com.docker.compose.project": "watchman-blog", "com.docker.compose.service": "db"}},
    "HostConfig": {},
    "NetworkSettings": {"Networks": {"watchman-blog_default": {}}},
    "Mounts": [],
    "State": {"Status": "running", "Running": true}
  }
]
===WATCHMAN_IMAGE===
[
  {"Id": "sha256:webimg", "Config": {"Env": ["PATH=/bin"], "Cmd": ["nginx"]}},
  {"Id": "sha256:dbimg", "Config": {"Env": ["GOSU_VERSION=1.17"], "Cmd": ["postgres"], "Entrypoint": ["docker-entrypoint.sh"]}}
]`, nil
	})
	w = callInspect(t, h, h.inspectContainer, "admin", "alice", `{"host_id":"h1","container":"watchman-blog-web-1"}`)
	res.Data = nil
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	p = res.Data
	if p == nil || p.AdoptComposeProject != "watchman-blog" || p.AlreadyManagedAppID != "" || p.WasOrphanWatchman {
		t.Fatalf("external project named watchman-blog was misclassified: %+v", p)
	}
	var doc adoptedComposeFile
	if err := yaml.Unmarshal([]byte(p.ComposeContent), &doc); err != nil {
		t.Fatal(err)
	}
	dbSvc := doc.Services["db"]
	if _, hasGosu := dbSvc.Environment["GOSU_VERSION"]; hasGosu {
		t.Errorf("sibling db image default GOSU_VERSION should be stripped: %+v", dbSvc.Environment)
	}
	if dbSvc.Environment["POSTGRES_PASSWORD"] != "secret" {
		t.Errorf("sibling db custom POSTGRES_PASSWORD missing: %+v", dbSvc.Environment)
	}
	if len(dbSvc.Entrypoint) != 0 || len(dbSvc.Command) != 0 {
		t.Errorf("sibling db image default entrypoint/cmd should be stripped: ep=%v cmd=%v", dbSvc.Entrypoint, dbSvc.Command)
	}
}

func TestAdoptStoppedPortlessContainerNotRestartedOnFailure(t *testing.T) {
	e, store, _ := newUpgradeTestEnv(t)
	var mu sync.Mutex
	var cmds []string
	prev := execOnAgent
	execOnAgent = func(_ context.Context, _ *rpc.Hub, _, command string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
		mu.Lock()
		cmds = append(cmds, command)
		mu.Unlock()
		switch {
		case strings.HasPrefix(command, "docker ps -a "):
			return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte("stopped-worker \n")}, nil
		case strings.Contains(command, "docker inspect --format '{{.State.Running}}'"):
			return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte("false\n")}, nil
		case strings.Contains(command, "docker run -d "):
			return &agentpb.ExecResult{ExitCode: 1, Stderr: []byte("fail")}, nil
		default:
			return &agentpb.ExecResult{ExitCode: 0}, nil
		}
	}
	t.Cleanup(func() { execOnAgent = prev })

	app := &Application{
		ID:             "app_stopped_adopt",
		Name:           "Worker",
		HostID:         "h1",
		SourceType:     "image",
		Image:          "alpine:latest",
		ContainerName:  "stopped-worker",
		AdoptContainer: "stopped-worker",
	}
	if err := store.PutApp(app); err != nil {
		t.Fatal(err)
	}
	dep, err := e.StartDeployment(app, "create", "tester")
	if err != nil {
		t.Fatal(err)
	}
	got := waitDeploymentTerminal(t, e, store, app.ID, dep.ID)
	if got.Status != DeployFailed {
		t.Fatalf("status = %q, want failed", got.Status)
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(cmds, "\n")
	if strings.Contains(joined, "docker start 'stopped-worker'") {
		t.Errorf("previously stopped container must NOT be started on failure; cmds:\n%s", joined)
	}
}
