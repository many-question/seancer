// Package ui embeds the shared, build-free web client.
package ui

import "embed"

//go:embed index.html favicon.svg app.css app.js badges.js i18n.js shell.js shells/*.js
var Files embed.FS
