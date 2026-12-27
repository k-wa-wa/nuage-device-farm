package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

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
  dfarm forward <lease_id> <local:remote>... [--secret <secret>]
  dfarm renew   <lease_id> [--secret <secret>] [--json]
  dfarm release <lease_id> [--secret <secret>] [--json]
  dfarm list    [--json]

共通環境変数 / フラグ:
  DEVICE_FARM_SERVER_URL    (--server)       予約サーバーの URL
  DEVICE_FARM_JWT_FILE      (--jwt-file)     SPIFFE JWT-SVID ファイルのパス（毎回読む）
  DEVICE_FARM_LEASE_SECRET  (--secret)       貸出の秘密値`)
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
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	if strings.TrimSpace(*app) == "" || strings.TrimSpace(*branch) == "" {
		fmt.Fprintln(stderr, "--app と --branch は必須である")
		return ExitUsage
	}
	c, err := NewClient(*server, *jwtFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}
	res, err := c.Acquire(ctx, *app, *branch, tags)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitCodeForError(err)
	}
	if res.Status == "queued" && *wait && res.Queue != nil {
		qid := res.Queue.ID
		qsec := res.QueueSecret
		ticker := time.NewTicker(*pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return ExitInterrupted
			case <-ticker.C:
				q, err := c.GetQueue(ctx, qid, qsec)
				if err != nil {
					fmt.Fprintln(stderr, err)
					return ExitCodeForError(err)
				}
				if q.Status == "assigned" {
					claimed, err := c.ClaimQueue(ctx, qid, qsec)
					if err != nil {
						var apiErr *APIError
						if errors.As(err, &apiErr) && apiErr.Status == 409 {
							continue
						}
						fmt.Fprintln(stderr, err)
						return ExitCodeForError(err)
					}
					res = claimed
					goto done
				}
				if q.Status == "cancelled" {
					fmt.Fprintln(stderr, "順番待ちが取り消された")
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

func cmdRenew(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("renew", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server, jwtFile, jsonOut := addCommonFlags(fs)
	secret := fs.String("secret", "", "貸出の秘密値")
	secretFile := fs.String("secret-file", "", "貸出の秘密値ファイル")
	if err := fs.Parse(args); err != nil {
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
	if err := fs.Parse(args); err != nil {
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
	if err := fs.Parse(args); err != nil {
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
	if err := fs.Parse(args); err != nil {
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

	var wg sync.WaitGroup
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
				go func(localConn net.Conn) {
					wsConn, err := c.DialForwardWS(fctx, leaseID, sec, mapping.RemotePort)
					if err != nil {
						fmt.Fprintf(stderr, "中継接続失敗 (port %d): %v\n", mapping.RemotePort, err)
						_ = localConn.Close()
						return
					}
					if err := BridgeTCPAndWS(fctx, localConn, wsConn); err != nil {
						fmt.Fprintf(stderr, "中継終了 (port %d): %v\n", mapping.RemotePort, err)
					}
				}(conn)
			}
		}(ln, m)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ExitInterrupted
	}
	return ExitOK
}
