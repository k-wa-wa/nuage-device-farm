package migrations

import "embed"

// Files は埋め込み済みの SQL マイグレーションファイル群である。
//
//go:embed *.sql
var Files embed.FS
