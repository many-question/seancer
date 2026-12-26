// Package ui embeds the shared, build-free web client.
package ui

import "embed"

//go:embed index.html app.css app.js shell.js shells/*.js
var Files embed.FS
