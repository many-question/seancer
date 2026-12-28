// Package opsui embeds the local operations console.
package opsui

import "embed"

//go:embed index.html favicon.svg app.css app.js
var Files embed.FS
