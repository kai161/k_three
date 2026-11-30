package web

import "embed"

// Files contains the static H5 application.
//
//go:embed index.html styles.css api.js app.js state.js assets/unwind.svg
var Files embed.FS
