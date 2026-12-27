package httpadapter

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
)

type errorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeDomainError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidInput):
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error(), Code: "invalid_input"})
	case errors.Is(err, domain.ErrPolicyDenied):
		writeJSON(w, http.StatusForbidden, errorResponse{Error: err.Error(), Code: "policy_denied"})
	case errors.Is(err, domain.ErrUnauthorized):
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: err.Error(), Code: "unauthorized"})
	case errors.Is(err, domain.ErrAuthUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: err.Error(), Code: "auth_unavailable"})
	case errors.Is(err, domain.ErrForbidden):
		writeJSON(w, http.StatusForbidden, errorResponse{Error: err.Error(), Code: "forbidden"})
	case errors.Is(err, domain.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errorResponse{Error: err.Error(), Code: "not_found"})
	case errors.Is(err, domain.ErrLeaseExpired):
		writeJSON(w, http.StatusGone, errorResponse{Error: err.Error(), Code: "lease_expired"})
	case errors.Is(err, domain.ErrConflict):
		writeJSON(w, http.StatusConflict, errorResponse{Error: err.Error(), Code: "conflict"})
	case errors.Is(err, domain.ErrNoDeviceReady):
		writeJSON(w, http.StatusConflict, errorResponse{Error: err.Error(), Code: "no_device_ready"})
	default:
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "内部エラーが発生した", Code: "internal_error"})
	}
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func extractBearer(r *http.Request) (string, error) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if auth == "" {
		return "", domain.ErrUnauthorized
	}
	prefix, token, ok := strings.Cut(auth, " ")
	if !ok || !strings.EqualFold(prefix, "Bearer") || strings.TrimSpace(token) == "" {
		return "", domain.ErrUnauthorized
	}
	return strings.TrimSpace(token), nil
}

// DeviceDTO は Web UI / API 向けのデバイス表現（IP アドレスなし）。
type DeviceDTO struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	Hostname        string     `json:"hostname"`
	DeviceType      string     `json:"device_type"`
	Tags            []string   `json:"tags"`
	Network         string     `json:"network"`
	Disabled        bool       `json:"disabled"`
	NeedsAttention  bool       `json:"needs_attention"`
	AttentionReason string     `json:"attention_reason"`
	HealthStatus    string     `json:"health_status"`
	HealthErrorKind string     `json:"health_error_kind"`
	HealthMessage   string     `json:"health_message"`
	LastCheckedAt   *time.Time `json:"last_checked_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

func toDeviceDTO(d domain.Device) DeviceDTO {
	tags := d.Tags
	if tags == nil {
		tags = []string{}
	}
	return DeviceDTO{
		ID:              d.ID,
		Name:            d.Name,
		Hostname:        d.Hostname,
		DeviceType:      d.DeviceType,
		Tags:            tags,
		Network:         d.Network,
		Disabled:        d.Disabled,
		NeedsAttention:  d.NeedsAttention,
		AttentionReason: d.AttentionReason,
		HealthStatus:    string(d.HealthStatus),
		HealthErrorKind: string(d.HealthErrorKind),
		HealthMessage:   d.HealthMessage,
		LastCheckedAt:   d.LastCheckedAt,
		CreatedAt:       d.CreatedAt,
		UpdatedAt:       d.UpdatedAt,
	}
}

// LeaseDTO は秘密値を含まない貸出表現。
type LeaseDTO struct {
	ID             string     `json:"id"`
	DeviceID       string     `json:"device_id"`
	App            string     `json:"app"`
	Branch         string     `json:"branch"`
	RequestedTags  []string   `json:"requested_tags"`
	CallerSPIFFEID string     `json:"caller_spiffe_id"`
	Status         string     `json:"status"`
	EndedReason    string     `json:"ended_reason,omitempty"`
	StartedAt      time.Time  `json:"started_at"`
	LastActivityAt time.Time  `json:"last_activity_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	EndedAt        *time.Time `json:"ended_at,omitempty"`
}

func toLeaseDTO(l domain.Lease) LeaseDTO {
	tags := l.RequestedTags
	if tags == nil {
		tags = []string{}
	}
	return LeaseDTO{
		ID:             l.ID,
		DeviceID:       l.DeviceID,
		App:            l.App,
		Branch:         l.Branch,
		RequestedTags:  tags,
		CallerSPIFFEID: l.CallerSPIFFEID,
		Status:         string(l.Status),
		EndedReason:    string(l.EndedReason),
		StartedAt:      l.StartedAt,
		LastActivityAt: l.LastActivityAt,
		ExpiresAt:      l.ExpiresAt,
		EndedAt:        l.EndedAt,
	}
}

// ReservationDTO は予約表現。
type ReservationDTO struct {
	ID         string     `json:"id"`
	DeviceID   string     `json:"device_id"`
	ReservedBy string     `json:"reserved_by"`
	Note       string     `json:"note"`
	Mode       string     `json:"mode"`
	StartsAt   time.Time  `json:"starts_at"`
	EndsAt     *time.Time `json:"ends_at,omitempty"`
	ReleasedAt *time.Time `json:"released_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

func toReservationDTO(r domain.Reservation) ReservationDTO {
	return ReservationDTO{
		ID:         r.ID,
		DeviceID:   r.DeviceID,
		ReservedBy: r.ReservedBy,
		Note:       r.Note,
		Mode:       string(r.Mode),
		StartsAt:   r.StartsAt,
		EndsAt:     r.EndsAt,
		ReleasedAt: r.ReleasedAt,
		CreatedAt:  r.CreatedAt,
	}
}

// QueueDTO は秘密値を含まない順番待ち表現。
type QueueDTO struct {
	ID               string     `json:"id"`
	App              string     `json:"app"`
	Branch           string     `json:"branch"`
	RequestedTags    []string   `json:"requested_tags"`
	CallerSPIFFEID   string     `json:"caller_spiffe_id"`
	Status           string     `json:"status"`
	AssignedDeviceID *string    `json:"assigned_device_id,omitempty"`
	Position         int        `json:"position,omitempty"`
	HeartbeatAt      time.Time  `json:"heartbeat_at"`
	ClaimExpiresAt   *time.Time `json:"claim_expires_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
}

func toQueueDTO(q domain.QueueEntry, pos int) QueueDTO {
	tags := q.RequestedTags
	if tags == nil {
		tags = []string{}
	}
	return QueueDTO{
		ID:               q.ID,
		App:              q.App,
		Branch:           q.Branch,
		RequestedTags:    tags,
		CallerSPIFFEID:   q.CallerSPIFFEID,
		Status:           string(q.Status),
		AssignedDeviceID: q.AssignedDeviceID,
		Position:         pos,
		HeartbeatAt:      q.HeartbeatAt,
		ClaimExpiresAt:   q.ClaimExpiresAt,
		CreatedAt:        q.CreatedAt,
	}
}

// DeviceViewDTO は一覧表示用の総合デバイス状態。
type DeviceViewDTO struct {
	Device            DeviceDTO        `json:"device"`
	State             string           `json:"state"`
	ActiveLease       *LeaseDTO        `json:"active_lease,omitempty"`
	ActiveReservation *ReservationDTO  `json:"active_reservation,omitempty"`
	Reservations      []ReservationDTO `json:"reservations"`
}
