package auth

import (
	"regexp"
	"testing"
)

func TestGenerateMachineCodeMatchesPluginShape(t *testing.T) {
	code := GenerateMachineCode()
	if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(code) {
		t.Fatalf("machine_code 格式不正确: %q", code)
	}
	if !ValidMachineCode(code) {
		t.Fatalf("ValidMachineCode returned false for %q", code)
	}
}

func TestGenerateMachineCodeIsDeterministic(t *testing.T) {
	// csc 的 machine_id 由 platform-hostname-username 摘要得到，同一台机器必须稳定，
	// 否则上游每次都会把 Router 当成一台新设备。
	if GenerateMachineCode() != GenerateMachineCode() {
		t.Fatal("同一台机器上 machine_code 不稳定")
	}
}

func TestGenerateStateMatchesPluginShape(t *testing.T) {
	state := GenerateState()
	if !regexp.MustCompile(`^[0-9a-f]{12}\.[0-9a-f]{12}$`).MatchString(state) {
		t.Fatalf("state 格式不正确: %q", state)
	}
}

func TestGenerateStateIsUnique(t *testing.T) {
	if GenerateState() == GenerateState() {
		t.Fatal("两次生成的 state 相同")
	}
}
