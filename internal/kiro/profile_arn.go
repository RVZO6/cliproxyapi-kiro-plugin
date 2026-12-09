package kiro

import (
	"strings"
	"sync"
)

var discoveredProfileArns sync.Map // clientID|refreshToken|region -> arn

// resolveProfileArn returns the stored ARN, else a discovered one (IdC
// accounts), else "".
func resolveProfileArn(cred kiroCredential, callbackID, region string) string {
	if arn := strings.TrimSpace(cred.ProfileArn); arn != "" {
		return arn
	}
	// Only IdC (organization) accounts may call ListAvailableProfiles;
	// Builder ID and social accounts get AccessDenied.
	if !strings.EqualFold(strings.TrimSpace(cred.AuthMethod), idcAuthMethod) {
		return ""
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
