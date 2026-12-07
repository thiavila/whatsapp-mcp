package main

import "testing"

func TestHistoryDirIsOptionalAndKeepsSessionPrivate(t *testing.T) {
	defaults, err := loadBridgeConfig([]string{"-store-dir", "/private/session"}, func(string) string { return "" })
	if err != nil || defaults.StoreDir != defaults.HistoryDir {
		t.Fatalf("default history location: %+v, %v", defaults, err)
	}
	env := func(key string) string {
		if key == "WHATSAPP_BRIDGE_HISTORY_DIR" {
			return "/shared/history"
		}
		return ""
	}
	config, err := loadBridgeConfig([]string{"-store-dir", "/private/session"}, env)
	if err != nil || config.StoreDir != "/private/session" || config.HistoryDir != "/shared/history" {
		t.Fatalf("separate history location: %+v, %v", config, err)
	}
	if _, err := loadBridgeConfig([]string{"-check-store"}, env); err == nil {
		t.Fatal("disposable store validation must not inspect a separate history directory")
	}
}
