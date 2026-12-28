package domain

import "time"

// ReservationMode は予約の終了方式である。
type ReservationMode string

const (
	ReservationWindow        ReservationMode = "window"
	ReservationUntilReleased ReservationMode = "until_released"
)

// Reservation は人間による Web UI 予約である。
// EndsAt が nil の場合は「返すまで」の予約を表す。
type Reservation struct {
	ID         string
	DeviceID   string
	ReservedBy string
	Note       string
	Mode       ReservationMode
	StartsAt   time.Time
	EndsAt     *time.Time
	ReleasedAt *time.Time
	CreatedAt  time.Time
}

// IsActiveAt は指定時刻において予約が進行中かを返す。
func (r Reservation) IsActiveAt(now time.Time) bool {
	if r.ReleasedAt != nil {
		return false
	}
	if now.Before(r.StartsAt) {
		return false
	}
	if r.EndsAt == nil {
		return true
	}
	return now.Before(*r.EndsAt)
}

// IsUpcomingOrActiveAt は指定時刻以降に有効な予約かを返す。
func (r Reservation) IsUpcomingOrActiveAt(now time.Time) bool {
	if r.ReleasedAt != nil {
		return false
	}
	if r.EndsAt == nil {
		return true
	}
	return now.Before(*r.EndsAt)
}

// Overlaps は 2 つの予約時間帯 [StartsAt, EndsAt) が重なるかを判定する。
// EndsAt == nil は正の無限大として扱う。
func (r Reservation) Overlaps(other Reservation) bool {
	if r.ReleasedAt != nil || other.ReleasedAt != nil {
		return false
	}
	// r が other の開始以前に終わる場合は重ならない
	if r.EndsAt != nil && !r.EndsAt.After(other.StartsAt) {
		return false
	}
	// other が r の開始以前に終わる場合は重ならない
	if other.EndsAt != nil && !other.EndsAt.After(r.StartsAt) {
		return false
	}
	return true
}
