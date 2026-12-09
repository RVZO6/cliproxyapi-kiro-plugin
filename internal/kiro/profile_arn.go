package kiro

import (
	"strings"
	"sync"
)

// Builder ID and social accounts have no profile of their own; Kiro IDE sends
// these fixed shared ARNs for them.
const (
	builderIDProfileArn = "arn:aws:codewhisperer:us-east-1:638616132270:profile/AAAACCCCXXXX"
	socialProfileArn    = "arn:aws:codewhisperer:us-east-1:699475941385:profile/EHGA3GRVQMUK"
)

var discoveredProfileArns sync.Map // clientID|refreshToken|region -> arn

// resolveProfileArn returns the stored ARN, else a discovered one (IdC
// accounts), else the fixed shared ARN for Builder ID and social accounts.
func resolveProfileArn(cred kiroCredential, callbackID, region string) string {
	if arn := strings.TrimSpace(cred.ProfileArn); arn != "" {
		return arn
	}
	// Only IdC (organization) accounts may call ListAvailableProfiles;
	// Builder ID and social accounts get AccessDenied.
	switch method := strings.TrimSpace(cred.AuthMethod); {
	case strings.EqualFold(method, "social"):
		return socialProfileArn
	case !strings.EqualFold(method, idcAuthMethod):
		return builderIDProfileArn
	}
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
