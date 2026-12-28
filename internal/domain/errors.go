package domain

import "errors"

var (
	ErrInvalidPolicy   = errors.New("ポリシー設定が不正である")
	ErrInvalidInput    = errors.New("入力が不正である")
	ErrPolicyDenied    = errors.New("ポリシーにより拒否された")
	ErrNotFound        = errors.New("対象が見つからない")
	ErrConflict        = errors.New("状態が競合している")
	ErrUnauthorized    = errors.New("認証に失敗した")
	ErrAuthUnavailable = errors.New("認証基盤へ接続できない")
	ErrForbidden       = errors.New("認可に失敗した")
	ErrLeaseExpired    = errors.New("貸出が失効している")
	ErrNoDeviceReady   = errors.New("条件に合う空き台が無い")
)
