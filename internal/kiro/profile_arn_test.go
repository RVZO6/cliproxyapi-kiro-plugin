package kiro

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"

	"github.com/xiaokui-dev/cliproxyapi-kiro-plugin/internal/hostapi"
)

func builderIDExecutorRequest(t *testing.T) []byte {
	t.Helper()
	payload, _ := json.Marshal(claudeRequest{Model: "claude-sonnet-4-5", Messages: []claudeMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}}})
	storage, _ := json.Marshal(kiroCredential{AccessToken: "at", AuthMethod: "builder-id", Region: "us-east-1"})
	raw, err := json.Marshal(executorRequest{ExecutorRequest: pluginapi.ExecutorRequest{Model: "claude-sonnet-4-5", Payload: payload, StorageJSON: storage}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func resetSharedState(t *testing.T) {
	t.Helper()
	sharedMu.Lock()
	sharedArns = map[string]string{sharedKindBuilderID: builderIDProfileArn, sharedKindSocial: socialProfileArn}
	sharedMu.Unlock()
	candidateMu.Lock()
	candidateArns, candidateFetched, candidateOK = nil, time.Time{}, false
	candidateMu.Unlock()
}

func TestResolveProfileArnDefaults(t *testing.T) {
	resetSharedState(t)
	cases := map[string]string{"builder-id": builderIDProfileArn, "": builderIDProfileArn, "social": socialProfileArn}
	for method, want := range cases {
		if got := resolveProfileArn(kiroCredential{AuthMethod: method}, "", "us-east-1"); got != want {
			t.Fatalf("%q: got %q want %q", method, got, want)
		}
	}
	if got := resolveProfileArn(kiroCredential{AuthMethod: "builder-id", ProfileArn: "stored"}, "", "us-east-1"); got != "stored" {
		t.Fatalf("stored ARN not kept: %q", got)
	}
}

func TestProfileArnRejected(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   bool
	}{
		{400, `{"message":"profileArn is required for this request."}`, true},
		{400, `{"message":"Invalid profileArn."}`, true},
		{403, `{"message":"The bearer token included in the request is invalid."}`, true},
		{400, `{"message":"Improperly formed request."}`, false},
		{429, `{"message":"Too many requests"}`, false},
	}
	for _, tc := range cases {
		if got := profileArnRejected(tc.status, []byte(tc.body)); got != tc.want {
			t.Fatalf("%d %s: got %v", tc.status, tc.body, got)
		}
	}
}

const newBuilderArn = "arn:aws:codewhisperer:us-east-1:111122223333:profile/NEWPROFILE01"

func fakeKiroWeb(t *testing.T, generate func(arn string) int) *int {
	t.Helper()
	old := kiroHTTPDo
	t.Cleanup(func() { kiroHTTPDo = old })
	pageFetches := 0
	kiroHTTPDo = func(req hostapi.HTTPRequest) (*hostapi.HTTPResponse, error) {
		switch {
		case req.URL == kiroWebPortalURL:
			pageFetches++
			return &hostapi.HTTPResponse{StatusCode: 200, Body: []byte(manyScriptsPage)}, nil
		case strings.HasSuffix(req.URL, "vendor.js"):
			// Minified, with names that change; only the ARN syntax matters.
			return &hostapi.HTTPResponse{StatusCode: 200, Body: []byte(`x.Q={[e.B]:"arn:aws:codewhisperer:us-west-2:950860350223:profile/AAAACCCCXXXX",[e.P]:"` + newBuilderArn + `"},y.Z={[e.P]:"` + socialProfileArn + `"}`)}, nil
		case strings.HasSuffix(req.URL, "main.js"):
			return &hostapi.HTTPResponse{StatusCode: 200, Body: []byte(`console.log(1)`)}, nil
		case strings.Contains(req.URL, "generateAssistantResponse"):
			arn := ""
			if i := strings.Index(string(req.Body), `"profileArn":"`); i >= 0 {
				rest := string(req.Body)[i+len(`"profileArn":"`):]
				arn = rest[:strings.Index(rest, `"`)]
			}
			status := generate(arn)
			if status != 200 {
				return &hostapi.HTTPResponse{StatusCode: status, Body: []byte(`{"message":"The bearer token included in the request is invalid."}`)}, nil
			}
			return &hostapi.HTTPResponse{StatusCode: 200, Body: encodeFrame("assistantResponseEvent", `{"content":"OK"}`)}, nil
		}
		return &hostapi.HTTPResponse{StatusCode: http.StatusNotFound}, nil
	}
	return &pageFetches
}

func TestCandidatesFromMinifiedBundle(t *testing.T) {
	resetSharedState(t)
	fakeKiroWeb(t, func(string) int { return 200 })
	got := sharedProfileArnCandidates("", "us-east-1", builderIDProfileArn)
	want := []string{newBuilderArn, socialProfileArn}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v (other regions must be excluded)", got, want)
	}
}

func TestExecutorAdoptsNewSharedArn(t *testing.T) {
	resetSharedState(t)
	pages := fakeKiroWeb(t, func(arn string) int {
		if arn == newBuilderArn {
			return 200
		}
		return 403
	})
	for i := 0; i < 2; i++ {
		res, errEnv, err := fetchKiroEvents(builderIDExecutorRequest(t))
		if err != nil || errEnv != nil {
			t.Fatalf("run %d: err=%v env=%s", i, err, errEnv)
		}
		if res == nil || res.text != "OK" {
			t.Fatalf("run %d: got %+v", i, res)
		}
	}
	if got := currentSharedArn(sharedKindBuilderID); got != newBuilderArn {
		t.Fatalf("shared ARN not updated: %q", got)
	}
	if *pages != 1 {
		t.Fatalf("bundle fetched %d times, want 1", *pages)
	}
}

// Like the live page: many chunk scripts, with the vendor bundle listed late.
var manyScriptsPage = func() string {
	var b strings.Builder
	for i := 0; i < 45; i++ {
		b.WriteString(`<link rel="modulepreload" href="https://assets.app.kiro.dev/files/x/chunk-` + string(rune('a'+i%26)) + string(rune('a'+i/26)) + `.js">`)
	}
	b.WriteString(`<script src="https://assets.app.kiro.dev/releases/abc/vendor.js"></script><script src="/main.js"></script>`)
	return b.String()
}()
