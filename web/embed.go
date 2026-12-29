// Package web 把前端静态资源编进二进制，部署时只需要一个可执行文件。
package web

import "embed"

// Files 是前端资源：index.html、styles.css、app.js、api.js、favicon.svg。
//
//go:embed index.html styles.css app.js api.js favicon.svg
var Files embed.FS
