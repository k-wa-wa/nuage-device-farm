package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/infra/spiffe"
)

type boolFlag interface {
	IsBoolFlag() bool
}

// parseInterspersed は位置引数の前後どちらにフラグがあっても解釈する。
// Go 標準 flag.FlagSet は最初の位置引数で解析を止めるため、先にフラグを前へ寄せる。
func parseInterspersed(fs *flag.FlagSet, args []string) error {
	var flagsPart []string
	var posPart []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posPart = append(posPart, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			posPart = append(posPart, arg)
			continue
		}
		trimmed := strings.TrimPrefix(arg, "--")
		if trimmed == arg {
			trimmed = strings.TrimPrefix(arg, "-")
		}
		name, _, hasEq := strings.Cut(trimmed, "=")
		f := fs.Lookup(name)
		if f == nil {
			flagsPart = append(flagsPart, arg)
			continue
		}
		flagsPart = append(flagsPart, arg)
		if hasEq {
			continue
		}
		if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			flagsPart = append(flagsPart, args[i])
		}
	}
	return fs.Parse(append(flagsPart, posPart...))
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		t := strings.TrimSpace(part)
		if t != "" {
			*s = append(*s, t)
		}
	}
	return nil
}

// PortMapping は `2222:22` のようなローカル:リモートの転送指定である。
type PortMapping struct {
	LocalAddr  string
	LocalPort  int
	RemotePort int
}

// ParsePortMapping は `local:remote` または `bind:local:remote` を解析する。
func ParsePortMapping(spec string) (PortMapping, error) {
	parts := strings.Split(strings.TrimSpace(spec), ":")
	switch len(parts) {
	case 2:
		lp, err1 := strconv.Atoi(parts[0])
		rp, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil || lp <= 0 || lp > 65535 || rp <= 0 || rp > 65535 {
			return PortMapping{}, fmt.Errorf("ポート転送指定 %q が不正である", spec)
		}
		return PortMapping{LocalAddr: "127.0.0.1", LocalPort: lp, RemotePort: rp}, nil
	case 3:
		lp, err1 := strconv.Atoi(parts[1])
		rp, err2 := strconv.Atoi(parts[2])
		if parts[0] == "" || err1 != nil || err2 != nil || lp <= 0 || lp > 65535 || rp <= 0 || rp > 65535 {
			return PortMapping{}, fmt.Errorf("ポート転送指定 %q が不正である", spec)
		}
		return PortMapping{LocalAddr: parts[0], LocalPort: lp, RemotePort: rp}, nil
	default:
		return PortMapping{}, fmt.Errorf("ポート転送指定 %q は local:remote 形式で指定すること", spec)
	}
}

// Run は dfarm CLI のメイン処理を実行し、終了コードを返す。
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return ExitUsage
	}
	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "acquire":
		return cmdAcquire(ctx, rest, stdout, stderr)
	case "claim":
		return cmdClaim(ctx, rest, stdout, stderr)
	case "cancel":
		return cmdCancel(ctx, rest, stdout, stderr)
	case "forward":
		return cmdForward(ctx, rest, stdout, stderr)
	case "renew":
		return cmdRenew(ctx, rest, stdout, stderr)
	case "release":
		return cmdRelease(ctx, rest, stdout, stderr)
	case "list":
		return cmdList(ctx, rest, stdout, stderr)
	case "help", "-h", "--help":
		printUsage(stdout)
		return ExitOK
	default:
		fmt.Fprintf(stderr, "不明なサブコマンド: %s\n", cmd)
		printUsage(stderr)
		return ExitUsage
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `使い方:
  dfarm acquire --app <app> --branch <branch> [--tag <tag>...] [--wait] [--json]
  dfarm claim   <queue_id> [--secret <secret>] [--json]
  dfarm cancel  <queue_id> [--secret <secret>] [--json]
  dfarm forward <lease_id> <local:remote>... [--secret <secret>]
  dfarm renew   <lease_id> [--secret <secret>] [--json]
  dfarm release <lease_id> [--secret <secret>] [--json]
  dfarm list    [--json]

共通環境変数 / フラグ:
  DEVICE_FARM_SERVER_URL    (--server)       予約サーバーの URL
  DEVICE_FARM_JWT_FILE      (--jwt-file)     SPIFFE JWT-SVID ファイルのパス（毎回読む）
  DEVICE_FARM_LEASE_SECRET  (--secret)       貸出または順番待ちの秘密値`)
}

func addCommonFlags(fs *flag.FlagSet) (server *string, jwtFile *string, jsonOut *bool) {
	server = fs.String("server", os.Getenv("DEVICE_FARM_SERVER_URL"), "予約サーバーの URL")
	jwtFile = fs.String("jwt-file", os.Getenv("DEVICE_FARM_JWT_FILE"), "JWT-SVID ファイルのパス")
	jsonOut = fs.Bool("json", false, "JSON 形式で出力する")
	return
}

func resolveSecret(flagVal, fileVal string) (string, error) {
	if s := strings.TrimSpace(flagVal); s != "" {
		return s, nil
	}
	if f := strings.TrimSpace(fileVal); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return "", fmt.Errorf("秘密値ファイル %s を読めない: %w", f, err)
		}
		if s := strings.TrimSpace(string(b)); s != "" {
			return s, nil
		}
	}
	if s := strings.TrimSpace(os.Getenv("DEVICE_FARM_LEASE_SECRET")); s != "" {
		return s, nil
	}
	return "", errors.New("貸出の秘密値 (--secret / --secret-file / DEVICE_FARM_LEASE_SECRET) が未設定である")
}

func printJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func isRetryableAcquireErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, spiffe.ErrTokenFileNotConfigured) ||
		errors.Is(err, spiffe.ErrTokenFileInvalid) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= 500
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func isRetryableWaitErr(err error) bool {
	if isRetryableAcquireErr(err) {
		return true
	}
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized
}

func cmdAcquire(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("acquire", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server, jwtFile, jsonOut := addCommonFlags(fs)
	app := fs.String("app", "", "アプリ名（必須）")
	branch := fs.String("branch", "", "ブランチ名（必須）")
	var tags stringList
	fs.Var(&tags, "tag", "要求タグ（複数指定可）")
	wait := fs.Bool("wait", false, "空きが無ければ順番待ちして取得できるまで待つ")
	pollInterval := fs.Duration("poll", 2*time.Second, "順番待ち確認の間隔")
	if err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	if strings.TrimSpace(*app) == "" || strings.TrimSpace(*branch) == "" {
		fmt.Fprintln(stderr, "--app と --branch は必須である")
		return ExitUsage
	}
	if strings.TrimSpace(*jwtFile) == "" {
		fmt.Fprintln(stderr, spiffe.ErrTokenFileNotConfigured)
		return ExitUsage
	}
	c, err := NewClient(*server, *jwtFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}

	reqID := newRequestID("acq")
	var res AcquireResponse
	const maxAcquireRetries = 3
	const maxTokenFileRetries = 3
	maxWaitBackoff := 5 * time.Second
	if *pollInterval > 0 && *pollInterval < maxWaitBackoff {
		maxWaitBackoff = *pollInterval
	}
	tokenErrCount := 0
	for attempt := 0; ; attempt++ {
		res, err = c.AcquireWithRequestID(ctx, *app, *branch, tags, reqID)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return ExitInterrupted
		}
		if errors.Is(err, spiffe.ErrTokenFileInvalid) {
			tokenErrCount++
			if tokenErrCount >= maxTokenFileRetries {
				fmt.Fprintln(stderr, err)
				return ExitUsage
			}
			fmt.Fprintf(stderr, "JWT ファイルの読み取りに失敗したため再試行する: %v\n", err)
			waitDur := time.Duration(tokenErrCount) * 200 * time.Millisecond
			select {
			case <-ctx.Done():
				return ExitInterrupted
			case <-time.After(waitDur):
			}
			continue
		}
		tokenErrCount = 0
		retryable := isRetryableAcquireErr(err)
		if *wait {
			retryable = isRetryableWaitErr(err)
		}
		if !retryable || (!*wait && attempt >= maxAcquireRetries) {
			fmt.Fprintln(stderr, err)
			return ExitCodeForError(err)
		}
		fmt.Fprintf(stderr, "貸出要求に一時的なエラーが発生したため再試行する: %v\n", err)
		waitDur := time.Duration(attempt+1) * 500 * time.Millisecond
		if *wait && waitDur > maxWaitBackoff {
			waitDur = maxWaitBackoff
		}
		select {
		case <-ctx.Done():
			return ExitInterrupted
		case <-time.After(waitDur):
		}
	}

	if res.Status == "queued" && *wait && res.Queue != nil {
		qid := res.Queue.ID
		qsec := res.QueueSecret
		claimReqID := newRequestID("clm")
		claimAttempted := false
		needCancelQueue := true
		defer func() {
			if !needCancelQueue {
				return
			}
			cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if cerr := c.CancelQueue(cancelCtx, qid, qsec); cerr != nil {
				fmt.Fprintf(stderr, "順番待ちの自動取消に失敗した: %v\n", cerr)
			}
			cancel()
		}()

		tokenErrCount = 0
		ticker := time.NewTicker(*pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return ExitInterrupted
			case <-ticker.C:
				q, err := c.GetQueue(ctx, qid, qsec)
				if err != nil {
					if ctx.Err() != nil {
						return ExitInterrupted
					}
					if errors.Is(err, spiffe.ErrTokenFileInvalid) {
						tokenErrCount++
						if tokenErrCount >= maxTokenFileRetries {
							fmt.Fprintln(stderr, err)
							return ExitUsage
						}
						fmt.Fprintf(stderr, "JWT ファイルの読み取りに失敗したため再試行する: %v\n", err)
						continue
					}
					tokenErrCount = 0
					if isRetryableWaitErr(err) {
						fmt.Fprintf(stderr, "順番待ち確認に失敗したため再試行する: %v\n", err)
						continue
					}
					var apiErr *APIError
					if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
						needCancelQueue = false
					}
					fmt.Fprintln(stderr, err)
					return ExitCodeForError(err)
				}
				tokenErrCount = 0
				if q.Status == "assigned" || (q.Status == "claimed" && claimAttempted) {
					claimAttempted = true
					claimed, err := c.ClaimQueueWithRequestID(ctx, qid, qsec, claimReqID)
					if err != nil {
						if ctx.Err() != nil {
							return ExitInterrupted
						}
						if errors.Is(err, spiffe.ErrTokenFileInvalid) {
							tokenErrCount++
							if tokenErrCount >= maxTokenFileRetries {
								fmt.Fprintln(stderr, err)
								return ExitUsage
							}
							fmt.Fprintf(stderr, "JWT ファイルの読み取りに失敗したため再試行する: %v\n", err)
							continue
						}
						tokenErrCount = 0
						if isRetryableWaitErr(err) {
							fmt.Fprintf(stderr, "順番待ちの受取に失敗したため再試行する: %v\n", err)
							continue
						}
						var apiErr *APIError
						if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict {
							if q.Status == "claimed" {
								needCancelQueue = false
								fmt.Fprintln(stderr, "順番待ちは既に受け取られている")
								return ExitConflict
							}
							continue
						}
						if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
							needCancelQueue = false
						}
						fmt.Fprintln(stderr, err)
						return ExitCodeForError(err)
					}
					needCancelQueue = false
					res = claimed
					goto done
				}
				if q.Status == "claimed" {
					needCancelQueue = false
					fmt.Fprintln(stderr, "順番待ちは既に別の呼び出し元に受け取られている")
					return ExitConflict
				}
				if q.Status == "cancelled" {
					needCancelQueue = false
					fmt.Fprintln(stderr, "順番待ちが取り消された")
					return ExitConflict
				}
				if q.Status == "expired" {
					needCancelQueue = false
					fmt.Fprintln(stderr, "順番待ちの期限が切れた")
					return ExitConflict
				}
			}
		}
	}
done:
	if *jsonOut {
		printJSON(stdout, res)
	} else if res.Status == "leased" && res.Lease != nil && res.Device != nil {
		fmt.Fprintf(stdout, "貸出成功: lease_id=%s device=%s (%s) expires_at=%s\n",
			res.Lease.ID, res.Device.Name, res.Device.Hostname, res.Lease.ExpiresAt.Format(time.RFC3339))
		fmt.Fprintf(stdout, "lease_secret=%s\n", res.LeaseSecret)
	} else if res.Queue != nil {
		fmt.Fprintf(stdout, "順番待ち: queue_id=%s position=%d\n", res.Queue.ID, res.Queue.Position)
		fmt.Fprintf(stdout, "queue_secret=%s\n", res.QueueSecret)
	}
	if res.Status == "queued" {
		return ExitQueued
	}
	return ExitOK
}

func cmdClaim(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("claim", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server, jwtFile, jsonOut := addCommonFlags(fs)
	secret := fs.String("secret", "", "順番待ちの秘密値")
	secretFile := fs.String("secret-file", "", "順番待ちの秘密値ファイル")
	if err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "使い方: dfarm claim <queue_id> [--secret <secret>]")
		return ExitUsage
	}
	queueID := fs.Arg(0)
	sec, err := resolveSecret(*secret, *secretFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}
	c, err := NewClient(*server, *jwtFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}
	res, err := c.ClaimQueueWithRequestID(ctx, queueID, sec, "claim-"+queueID)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitCodeForError(err)
	}
	if *jsonOut {
		printJSON(stdout, res)
	} else if res.Lease != nil && res.Device != nil {
		fmt.Fprintf(stdout, "受取成功: lease_id=%s device=%s (%s) expires_at=%s\n",
			res.Lease.ID, res.Device.Name, res.Device.Hostname, res.Lease.ExpiresAt.Format(time.RFC3339))
		fmt.Fprintf(stdout, "lease_secret=%s\n", res.LeaseSecret)
	}
	return ExitOK
}

func cmdCancel(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cancel", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server, jwtFile, jsonOut := addCommonFlags(fs)
	secret := fs.String("secret", "", "順番待ちの秘密値")
	secretFile := fs.String("secret-file", "", "順番待ちの秘密値ファイル")
	if err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "使い方: dfarm cancel <queue_id> [--secret <secret>]")
		return ExitUsage
	}
	queueID := fs.Arg(0)
	sec, err := resolveSecret(*secret, *secretFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}
	c, err := NewClient(*server, *jwtFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}
	if err := c.CancelQueue(ctx, queueID, sec); err != nil {
		fmt.Fprintln(stderr, err)
		return ExitCodeForError(err)
	}
	if *jsonOut {
		printJSON(stdout, map[string]any{"cancelled": true, "queue_id": queueID})
	} else {
		fmt.Fprintf(stdout, "順番待ちを取り消した: queue_id=%s\n", queueID)
	}
	return ExitOK
}

func cmdRenew(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("renew", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server, jwtFile, jsonOut := addCommonFlags(fs)
	secret := fs.String("secret", "", "貸出の秘密値")
	secretFile := fs.String("secret-file", "", "貸出の秘密値ファイル")
	if err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "使い方: dfarm renew <lease_id> [--secret <secret>]")
		return ExitUsage
	}
	leaseID := fs.Arg(0)
	sec, err := resolveSecret(*secret, *secretFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}
	c, err := NewClient(*server, *jwtFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}
	l, err := c.Renew(ctx, leaseID, sec)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitCodeForError(err)
	}
	if *jsonOut {
		printJSON(stdout, map[string]any{"lease": l})
	} else {
		fmt.Fprintf(stdout, "延長完了: lease_id=%s expires_at=%s\n", l.ID, l.ExpiresAt.Format(time.RFC3339))
	}
	return ExitOK
}

func cmdRelease(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("release", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server, jwtFile, jsonOut := addCommonFlags(fs)
	secret := fs.String("secret", "", "貸出の秘密値")
	secretFile := fs.String("secret-file", "", "貸出の秘密値ファイル")
	if err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "使い方: dfarm release <lease_id> [--secret <secret>]")
		return ExitUsage
	}
	leaseID := fs.Arg(0)
	sec, err := resolveSecret(*secret, *secretFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}
	c, err := NewClient(*server, *jwtFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}
	l, err := c.Release(ctx, leaseID, sec)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitCodeForError(err)
	}
	if *jsonOut {
		printJSON(stdout, map[string]any{"lease": l})
	} else {
		fmt.Fprintf(stdout, "返却完了: lease_id=%s\n", l.ID)
	}
	return ExitOK
}

func cmdList(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server, jwtFile, jsonOut := addCommonFlags(fs)
	if err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	c, err := NewClient(*server, *jwtFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}
	ov, err := c.List(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitCodeForError(err)
	}
	if *jsonOut {
		printJSON(stdout, ov)
		return ExitOK
	}
	for _, item := range ov.Devices {
		detail := ""
		if item.ActiveLease != nil {
			detail = fmt.Sprintf(" app=%s branch=%s expires=%s", item.ActiveLease.App, item.ActiveLease.Branch, item.ActiveLease.ExpiresAt.Format(time.RFC3339))
		} else if item.ActiveReservation != nil {
			detail = fmt.Sprintf(" reserved_by=%s", item.ActiveReservation.ReservedBy)
		} else if item.Device.HealthErrorKind != "" {
			detail = fmt.Sprintf(" health_error=%s", item.Device.HealthErrorKind)
		}
		fmt.Fprintf(stdout, "%-16s %-20s %-16s tags=%s%s\n",
			item.Device.Name, item.Device.Hostname, item.State, strings.Join(item.Device.Tags, ","), detail)
	}
	if len(ov.Queue) > 0 {
		fmt.Fprintf(stdout, "順番待ち: %d 件\n", len(ov.Queue))
	}
	return ExitOK
}

func cmdForward(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("forward", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server, jwtFile, _ := addCommonFlags(fs)
	secret := fs.String("secret", "", "貸出の秘密値")
	secretFile := fs.String("secret-file", "", "貸出の秘密値ファイル")
	pollInterval := fs.Duration("poll", 5*time.Second, "貸出有効性の監視間隔")
	if err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	if fs.NArg() < 2 {
		fmt.Fprintln(stderr, "使い方: dfarm forward <lease_id> <local:remote>... [--secret <secret>]")
		return ExitUsage
	}
	leaseID := fs.Arg(0)
	var mappings []PortMapping
	for _, spec := range fs.Args()[1:] {
		m, err := ParsePortMapping(spec)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return ExitUsage
		}
		mappings = append(mappings, m)
	}
	sec, err := resolveSecret(*secret, *secretFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}
	c, err := NewClient(*server, *jwtFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}

	// 待ち受けを開く前に貸出の有効性・秘密値・許可ポートを検証する
	detail, err := c.GetLease(ctx, leaseID, sec)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitCodeForError(err)
	}
	if detail.Lease.Status != "active" || !time.Now().Before(detail.Lease.ExpiresAt) {
		fmt.Fprintf(stderr, "貸出が有効ではない (status=%s)\n", detail.Lease.Status)
		return ExitConflict
	}
	for _, m := range mappings {
		if len(detail.AllowedPorts) > 0 && !slices.Contains(detail.AllowedPorts, m.RemotePort) {
			fmt.Fprintf(stderr, "ポート %d はデバイスタイプ %q で許可されていない\n", m.RemotePort, detail.Device.DeviceType)
			return ExitAuth
		}
	}

	var listeners []net.Listener
	for _, m := range mappings {
		addr := net.JoinHostPort(m.LocalAddr, strconv.Itoa(m.LocalPort))
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			for _, prev := range listeners {
				_ = prev.Close()
			}
			fmt.Fprintf(stderr, "ローカル待ち受け %s を開けない: %v\n", addr, err)
			return ExitError
		}
		listeners = append(listeners, ln)
		fmt.Fprintf(stdout, "転送開始: %s -> %s:%d\n", ln.Addr().String(), leaseID, m.RemotePort)
	}

	fctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-fctx.Done()
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()

	safeStderr := &syncWriter{w: stderr}

	var exitMu sync.Mutex
	exitCode := ExitOK
	failWith := func(code int, msg string) {
		exitMu.Lock()
		if exitCode == ExitOK {
			exitCode = code
			fmt.Fprintln(safeStderr, msg)
		}
		exitMu.Unlock()
		cancel()
	}

	// 貸出が返却・失効・予約開始で終わったら転送も終了コードを返して終わらせる。
	// 監視中の 401/403（JWT の定期失効や SPIRE 一時不調）や一時的な通信失敗では切らず、警告して再試行する。
	// 終了と判断するのは 404・410 か、status が active でないときに限る。
	var pollWG sync.WaitGroup
	if *pollInterval > 0 {
		pollWG.Add(1)
		go func() {
			defer pollWG.Done()
			ticker := time.NewTicker(*pollInterval)
			defer ticker.Stop()
			for {
				select {
				case <-fctx.Done():
					return
				case <-ticker.C:
					d, err := c.GetLease(fctx, leaseID, sec)
					if err != nil {
						if fctx.Err() != nil {
							return
						}
						var apiErr *APIError
						if errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusGone) {
							failWith(ExitConflict, fmt.Sprintf("貸出が終了または無効になった: %v", err))
							return
						}
						fmt.Fprintf(safeStderr, "貸出状態の監視に失敗した（接続は維持して再試行する）: %v\n", err)
						continue
					}
					if d.Lease.Status != "active" || !time.Now().Before(d.Lease.ExpiresAt) {
						failWith(ExitConflict, fmt.Sprintf("貸出が終了した (status=%s)", d.Lease.Status))
						return
					}
				}
			}
		}()
	}

	var wg sync.WaitGroup
	var connWG sync.WaitGroup
	for i, ln := range listeners {
		m := mappings[i]
		wg.Add(1)
		go func(listener net.Listener, mapping PortMapping) {
			defer wg.Done()
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				connWG.Add(1)
				go func(localConn net.Conn) {
					defer connWG.Done()
					wsConn, err := c.DialForwardWS(fctx, leaseID, sec, mapping.RemotePort)
					if err != nil {
						fmt.Fprintf(safeStderr, "中継接続失敗 (port %d): %v\n", mapping.RemotePort, err)
						_ = localConn.Close()
						var apiErr *APIError
						if errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusGone) {
							failWith(ExitConflict, err.Error())
						}
						return
					}
					if err := BridgeTCPAndWS(fctx, localConn, wsConn); err != nil {
						fmt.Fprintf(safeStderr, "中継終了 (port %d): %v\n", mapping.RemotePort, err)
					}
				}(conn)
			}
		}(ln, m)
	}
	wg.Wait()
	cancel()
	pollWG.Wait()
	connWG.Wait()
	if ctx.Err() != nil {
		return ExitInterrupted
	}
	exitMu.Lock()
	defer exitMu.Unlock()
	return exitCode
}
