package kiro

import "testing"

func TestResolveProfileArnDefaults(t *testing.T) {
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
