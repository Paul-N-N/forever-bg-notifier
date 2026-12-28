package main

import (
	"strings"
	"testing"
)

func TestStartWithWindows(t *testing.T) {
	defer func(key string) { runKey = key }(runKey)
	runKey = `Software\CompanionWindowTest`
	defer win(libReg.NewProc("RegDeleteKeyW"), currentUser, text16(runKey))
	w := &window{a: &app{id: "Test", args: []string{"--config", `C:\some folder\config.json`}}}
	if w.startup() {
		t.Fatal("on before it was set")
	}
	if err := w.setStartup(true); err != nil || !w.startup() {
		t.Fatalf("not on: %v", err)
	}
	if c := w.startupCommand(); !strings.HasSuffix(c, `--tray --config "C:\some folder\config.json"`) {
		t.Fatal(c)
	}
	w.a.args = nil // an entry for another copy is not ours
	if w.startup() {
		t.Fatal("took another copy's entry for its own")
	}
	if err := w.setStartup(false); err != nil {
		t.Fatal(err)
	}
	w.a.args = []string{"--config", `C:\some folder\config.json`}
	if w.startup() {
		t.Fatal("still on")
	}
}
