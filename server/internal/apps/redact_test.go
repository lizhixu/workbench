package apps

import (
	"encoding/base64"
	"os"
	"strings"
	"testing"
)

// redact must hide the token in both forms a failed git fetch can emit on
// stderr: the plain token and the base64 Basic-auth header gitAuthArgs builds.
func TestRedactPlainAndBasicAuthForms(t *testing.T) {
	const tok = "ghs_TestToken1234567890abcdef"
	b64 := base64.StdEncoding.EncodeToString([]byte("git:" + tok))
	if !strings.Contains(gitAuthArgs(tok), b64) {
		t.Fatalf("gitAuthArgs no longer uses the expected Basic form; update redact")
	}
	stderr := "fatal: unable to access 'https://x-access-token:" + tok + "@github.com/o/r.git/'\n" +
		"=> Send header: Authorization: Basic " + b64 + "\n"
	got := string(redact([]byte(stderr), tok))
	if strings.Contains(got, tok) || strings.Contains(got, b64) {
		t.Fatalf("token leaked after redact: %q", got)
	}
	if strings.Count(got, "$GIT_TOKEN") != 2 {
		t.Fatalf("want 2 placeholders, got %q", got)
	}
}

func TestRedactEmptyTokenPassthrough(t *testing.T) {
	in := []byte("fatal: repository not found")
	if got := string(redact(in, "")); got != string(in) {
		t.Fatalf("empty token changed output: %q", got)
	}
}

// Both git fetch call sites must redact stderr, not only stdout.
func TestGitFetchStderrRedactedAtCallSites(t *testing.T) {
	for _, f := range []string{"deploy.go", "migrate.go"} {
		src := readSourceForTest(t, f)
		if strings.Contains(src, "redact(res.GetStdout(), authToken), res.GetStderr())") {
			t.Fatalf("%s: git fetch stderr is written unredacted", f)
		}
	}
}

func readSourceForTest(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}
