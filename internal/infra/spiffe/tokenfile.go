package spiffe

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// ReadTokenFile は spiffe-helper が書き出す JWT-SVID ファイルを毎回読み込む。
// アトミック置換直後等で一時的に空・不完全だった場合は短時間待って再試行する。
func ReadTokenFile(path string) (string, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return "", fmt.Errorf("JWT ファイルパスが未設定である")
	}
	var lastErr error
	for i := 0; i < 3; i++ {
		if i > 0 {
			time.Sleep(50 * time.Millisecond)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			lastErr = err
			continue
		}
		tok := strings.TrimSpace(string(data))
		if isJWTFormat(tok) {
			return tok, nil
		}
		lastErr = fmt.Errorf("JWT ファイル %s の内容が空または不正な形式である", p)
	}
	return "", lastErr
}

func isJWTFormat(s string) bool {
	if s == "" {
		return false
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
	}
	return true
}
