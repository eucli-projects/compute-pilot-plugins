package assets

import (
	"embed"
	"io/fs"
)

//go:embed ui/*
var uiFiles embed.FS

// UIFS returns the sub-filesystem rooted at ui/ for the unified comfyui-colab cockpit.
func UIFS() fs.FS {
	sub, err := fs.Sub(uiFiles, "ui")
	if err != nil {
		return uiFiles
	}
	return sub
}
