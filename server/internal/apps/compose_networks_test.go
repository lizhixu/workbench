package apps

import (
	"strings"
	"testing"
)

func TestExternalComposeNetworks(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    []string
	}{
		{
			name: "external true",
			content: `
services:
  backend:
    image: jacyli/dns-mng:backend
    networks: [dokploy-network]
networks:
  dokploy-network:
    external: true
`,
			want: []string{"dokploy-network"},
		},
		{
			name: "named network plus internal one",
			content: `
networks:
  front:
    external: true
    name: shared-front
  back:
    driver: bridge
`,
			want: []string{"shared-front"},
		},
		{
			name: "legacy mapping form",
			content: `
networks:
  dokploy-network:
    external:
      name: real-dokploy-net
`,
			want: []string{"real-dokploy-net"},
		},
		{
			name: "duplicate names collapse",
			content: `
networks:
  a:
    external: true
    name: same
  b:
    external: true
    name: same
`,
			want: []string{"same"},
		},
		{
			name: "interpolated and invalid names are skipped",
			content: `
networks:
  interpolated:
    external: true
    name: ${NETWORK_NAME}
  leading-dash:
    external: true
    name: -bad
  dotted:
    external: true
    name: good.net_1
  plain:
    external: true
`,
			want: []string{"good.net_1", "plain"},
		},
		{
			name:    "no networks section",
			content: "services:\n  web:\n    image: nginx\n",
			want:    nil,
		},
		{
			name:    "broken yaml is left to compose itself",
			content: "networks: [\n",
			want:    nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := externalComposeNetworks(c.content)
			if strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestEnsureExternalNetworksScript(t *testing.T) {
	if got := ensureExternalNetworksScript(nil); got != "" {
		t.Errorf("no networks must produce no script, got %q", got)
	}
	script := ensureExternalNetworksScript([]string{"dokploy-network", "shared-front"})
	for _, want := range []string{
		"'dokploy-network' 'shared-front'",
		`docker network inspect -- "$N"`,
		`docker network create -- "$N"`,
		"已创建缺失的外部网络",
		// A dead daemon must fail the run, not be read as "nothing to create".
		"docker version",
		"创建外部网络失败",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q:\n%s", want, script)
		}
	}
	// Creating a network is idempotent: existing ones are skipped, never recreated.
	if strings.Index(script, "docker network create") < strings.Index(script, "docker network inspect") {
		t.Errorf("inspect must precede create:\n%s", script)
	}
}
