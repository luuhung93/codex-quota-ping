package main

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestLoadPluginDLL(t *testing.T) {
	path := os.Getenv("CPA_TEST_PLUGIN_DLL")
	if path == "" {
		t.Skip("set CPA_TEST_PLUGIN_DLL to the built plugin")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	dll, err := windows.LoadDLL(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dll.FindProc("cliproxy_plugin_init"); err != nil {
		t.Fatal(err)
	}
}
