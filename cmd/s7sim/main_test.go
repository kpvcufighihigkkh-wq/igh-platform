package main

import (
	"testing"

	"github.com/igh-platform/igh-platform/internal/shared/config"
)

// TestIsLoopbackAddr 守住"默认只能监听本机"这条安全边界。
func TestIsLoopbackAddr(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:1102":   true,
		"localhost:1102":   true,
		"[::1]:1102":       true,
		"0.0.0.0:1102":     false,
		"192.168.1.2:1102": false,
		"10.0.0.5:1103":    false,
		"not-an-addr":      false,
	}
	for addr, want := range cases {
		if got := isLoopbackAddr(addr); got != want {
			t.Errorf("isLoopbackAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestPickDevice(t *testing.T) {
	devices := []config.PLCDevice{
		{Code: "winder-L01"},
		{Code: "winder-L02"},
	}

	got, err := pickDevice(devices, "")
	if err != nil || got.Code != "winder-L01" {
		t.Fatalf("empty code should pick first: %v %q", err, got.Code)
	}
	got, err = pickDevice(devices, "winder-L02")
	if err != nil || got.Code != "winder-L02" {
		t.Fatalf("pick by code: %v %q", err, got.Code)
	}
	if _, err := pickDevice(devices, "missing"); err == nil {
		t.Fatal("unknown device should error")
	}
	if _, err := pickDevice(nil, ""); err == nil {
		t.Fatal("empty list should error")
	}
}
