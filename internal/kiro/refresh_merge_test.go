package kiro

import (
	"encoding/json"
	"testing"
)

func TestMergeCredentialStorageKeepsUnknownFields(t *testing.T) {
	original := []byte(`{"type":"kiro","accessToken":"old","refreshToken":"r","prefix":"kiro","disabled":false}`)
	out, err := mergeCredentialStorage(original, kiroCredential{Type: "kiro", AccessToken: "new", RefreshToken: "r2"})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["prefix"] != "kiro" || got["disabled"] != false {
		t.Fatalf("unknown fields lost: %v", got)
	}
	if got["accessToken"] != "new" || got["refreshToken"] != "r2" {
		t.Fatalf("credential fields not updated: %v", got)
	}
}

func TestMergeCredentialStorageBadOriginal(t *testing.T) {
	out, err := mergeCredentialStorage([]byte("not json"), kiroCredential{AccessToken: "a"})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil || got["accessToken"] != "a" {
		t.Fatalf("got %v, %v", got, err)
	}
}
