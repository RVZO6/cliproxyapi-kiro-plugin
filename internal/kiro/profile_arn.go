package kiro

import (
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xiaokui-dev/cliproxyapi-kiro-plugin/internal/hostapi"
)

// Builder ID and social accounts have no profile of their own; Kiro sends fixed
// shared ARNs for them. These are the defaults. If Kiro changes them, the
// executor finds the new value in Kiro's public web bundle (see
// sharedProfileArnCandidates) and keeps whichever candidate Kiro accepts.
const (
	builderIDProfileArn = "arn:aws:codewhisperer:us-east-1:638616132270:profile/AAAACCCCXXXX"
	socialProfileArn    = "arn:aws:codewhisperer:us-east-1:699475941385:profile/EHGA3GRVQMUK"

	kiroWebPortalURL      = "https://app.kiro.dev/"
	maxBundleScripts      = 40
	maxArnCandidateTries  = 6
	candidateCacheTTL     = time.Hour
	candidateFailureRetry = 10 * time.Minute
)

const (
	sharedKindBuilderID = "builder-id"
	sharedKindSocial    = "social"
)

var (
	// Matches by ARN syntax only, so minified names around it do not matter.
	profileArnPattern = regexp.MustCompile(`arn:aws:codewhisperer:([a-z0-9-]+):[0-9]{12}:profile/[A-Za-z0-9]+`)
	// Script URLs on any kiro.dev host, absolute or root-relative.
	bundleScriptPattern = regexp.MustCompile(`(?:https://[a-z0-9.-]+\.kiro\.dev)?/[A-Za-z0-9._~/-]+\.js`)

	discoveredProfileArns sync.Map // IdC: clientID|refreshToken|region -> arn

	sharedMu   sync.Mutex
	sharedArns = map[string]string{sharedKindBuilderID: builderIDProfileArn, sharedKindSocial: socialProfileArn}

	candidateMu      sync.Mutex
	candidateArns    []string
	candidateFetched time.Time
	candidateOK      bool
)

// sharedProfileKind reports which shared ARN a credential uses, or "" when it
// needs its own (stored or IdC) ARN.
func sharedProfileKind(cred kiroCredential) string {
	if strings.TrimSpace(cred.ProfileArn) != "" {
		return ""
	}
	switch method := strings.TrimSpace(cred.AuthMethod); {
	case strings.EqualFold(method, "social"):
		return sharedKindSocial
	case strings.EqualFold(method, idcAuthMethod):
		return ""
	default:
		return sharedKindBuilderID
	}
}

func currentSharedArn(kind string) string {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	return sharedArns[kind]
}

func rememberSharedArn(kind, arn string) {
	sharedMu.Lock()
	sharedArns[kind] = arn
	sharedMu.Unlock()
}

// resolveProfileArn returns the stored ARN, else the shared ARN for Builder ID
// and social accounts, else a discovered one (IdC accounts).
func resolveProfileArn(cred kiroCredential, callbackID, region string) string {
	if arn := strings.TrimSpace(cred.ProfileArn); arn != "" {
		return arn
	}
	if kind := sharedProfileKind(cred); kind != "" {
		return currentSharedArn(kind)
	}
	// Only IdC (organization) accounts may call ListAvailableProfiles.
	key := cred.ClientID + "|" + cred.RefreshToken + "|" + region
	if arn, ok := discoveredProfileArns.Load(key); ok {
		return arn.(string)
	}
	arn := discoverProfileArn(cred, callbackID, region)
	if arn != "" {
		discoveredProfileArns.Store(key, arn)
	}
	return arn
}

// profileArnRejected reports whether an upstream error can mean a wrong
// profileArn. A wrong shared ARN gives 400 "profileArn is required" / "Invalid
// profileArn", or 403 "bearer token ... invalid".
func profileArnRejected(status int, body []byte) bool {
	text := strings.ToLower(string(body))
	switch status {
	case http.StatusBadRequest:
		return strings.Contains(text, "profilearn")
	case http.StatusForbidden:
		return strings.Contains(text, "token") && strings.Contains(text, "invalid")
	}
	return false
}

// sharedProfileArnCandidates returns the distinct profile ARNs for region found
// in Kiro's public web portal page and its scripts, excluding skip. Results are
// cached; a failed scan is retried after candidateFailureRetry.
func sharedProfileArnCandidates(callbackID, region, skip string) []string {
	candidateMu.Lock()
	defer candidateMu.Unlock()
	age := time.Since(candidateFetched)
	if candidateFetched.IsZero() || (candidateOK && age > candidateCacheTTL) || (!candidateOK && age > candidateFailureRetry) {
		candidateArns = scanKiroBundleForArns(callbackID)
		candidateFetched = time.Now()
		candidateOK = len(candidateArns) > 0
	}
	var out []string
	for _, arn := range candidateArns {
		if arn == skip {
			continue
		}
		if m := profileArnPattern.FindStringSubmatch(arn); m != nil && m[1] == region {
			out = append(out, arn)
		}
		if len(out) == maxArnCandidateTries {
			break
		}
	}
	return out
}

func scanKiroBundleForArns(callbackID string) []string {
	page := fetchText(callbackID, kiroWebPortalURL)
	if page == "" {
		return nil
	}
	seen := map[string]bool{}
	var arns []string
	collect := func(text string) {
		for _, arn := range profileArnPattern.FindAllString(text, -1) {
			if !seen[arn] {
				seen[arn] = true
				arns = append(arns, arn)
			}
		}
	}
	collect(page)
	var scripts []string
	listed := map[string]bool{}
	for _, ref := range bundleScriptPattern.FindAllString(page, -1) {
		if strings.HasPrefix(ref, "/") {
			ref = strings.TrimSuffix(kiroWebPortalURL, "/") + ref
		}
		if !listed[ref] {
			listed[ref] = true
			scripts = append(scripts, ref)
		}
	}
	// The ARNs are in the vendor bundle today; scan likely files first in case
	// the page lists more scripts than maxBundleScripts.
	sort.SliceStable(scripts, func(i, j int) bool { return scriptRank(scripts[i]) < scriptRank(scripts[j]) })
	if len(scripts) > maxBundleScripts {
		scripts = scripts[:maxBundleScripts]
	}
	for _, ref := range scripts {
		collect(fetchText(callbackID, ref))
	}
	return arns
}

func fetchText(callbackID, url string) string {
	resp, err := kiroHTTPDo(hostapi.HTTPRequest{
		HostCallbackID: callbackID,
		Method:         http.MethodGet,
		URL:            url,
		Headers:        map[string][]string{"Accept": {"text/html,application/javascript,*/*"}},
	})
	if err != nil || resp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	return string(resp.Body)
}

func scriptRank(url string) int {
	name := strings.ToLower(url[strings.LastIndex(url, "/")+1:])
	switch {
	case strings.Contains(name, "vendor"):
		return 0
	case strings.Contains(name, "main"), strings.Contains(name, "api"), strings.Contains(name, "boot"):
		return 1
	}
	return 2
}
