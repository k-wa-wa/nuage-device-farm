# nuage-device-farm

順番に使う実機（Raspberry Pi など）や常設 VM を予約・貸出し、借りた台へ TCP を中継する仕組みである。

## 特徴と境界

- 増やせず順番に使う機器を管理する。Pod や使い捨て VM を作成する機能は持たない。
- 特定のアプリ（vertfx など）を知らない。OS 更新・測定・後始末は借り手の責任である。
- SSH 鍵などの認証情報を一切保持しない。中継は TCP のバイト列を素通しするだけである。
- IP アドレスは入力させない。ホスト名（`.local`）を 5353/udp の直接 A 問い合わせで解決し、結果と範囲を検証する。
- 接続先範囲と許可ポート・許可呼び出し元は git の設定（`config/policy.yaml` / `config/callers.yaml`）で固定し、Web UI からは変更できない。

## 構成

- `cmd/server` — 予約サーバー（Go + PostgreSQL）。API・WebSocket 中継・死活監視（30 秒ごと）・失効/予約管理を行う。
- `cmd/relay` — `egress-gateway`（NixOS）で動く中継役。mDNS 直接問い合わせ・候補探索・ポリシー検証付き TCP ダイヤルを担う。
- `cmd/dfarm` — 利用者向け CLI。`acquire` / `claim` / `cancel` / `forward` / `renew` / `release` / `list` を提供する。
- `cmd/devstack` — 手元確認用コマンド。擬似デバイス（TCP エコー + 模擬 mDNS）・中継役・JWKS・予約サーバーをまとめて起動する。
- `frontend/` — Web UI（React 19 + TypeScript + Vite + `@nuage/ui`、ダークテーマ専用・スマホ対応）。
- `k8s/` — Kubernetes マニフェスト（`base` と `overlays/prod`）。
- `config/` — git 管理のポリシー設定と許可リスト。

## 手元で擬似デバイス付きで起動する手順

実機・本番 k8s・SPIRE・DB には触れず、手元だけで画面と CLI を確認できる。

1. フロントエンドをビルドする。

```bash
cd frontend
bun install
bun run build
cd ..
```

2. 擬似デバイス付きの開発用スタックを起動する。

```bash
go run ./cmd/devstack --listen 127.0.0.1:8080 --static ./frontend/dist
```

3. ブラウザで `http://127.0.0.1:8080` を開く。
   - 初期状態で次の 4 台と順番待ち 2 件が表示される（すべてタグ `vertfx-pi`）。
     - `vertfx-1.local` — 使用中（`vertfx` / `feat/looper`）＋将来の時間帯予約
     - `vertfx-2.local` — 「返すまで」の予約中（`k-wa-wa`）
     - `vertfx-3.local` — 要確認＋将来の時間帯予約
     - `vertfx-4.local` — デバイスに接続できません（模擬 mDNS 無応答）
   - 使用中と予約の帯は同じ 1 色で表示し、帯の文字（アプリ名とブランチ、または予約者名）と詳細画面で区別する。終わりが決まっていない貸出と「返すまで」の予約は右端を破線で示す。
   - 上部のカレンダーボタン（日付表示）を押すとブラウザ標準のカレンダーが開き、離れた日の表へ移れる（「今」ボタンで戻れる）。
   - 空いた時間マスを押すかドラッグすると予約モーダルが開き（開始・終了の日付もカレンダーから選択可能）、帯を押すと詳細確認・予約の取り消し／終了ができる。
   - 左のデバイス名を押すと管理モーダルが開き、要確認の解除・編集・貸出停止／再開・削除ができる。死活監視で接続できないときは、原因（名前解決・接続不能・許可範囲・中継役）にかかわらず画面では「デバイスに接続できません」と表示する（原因の区別は API の `health_error_kind` とログに残す）。
   - 表の最後の「＋ デバイスを追加」→「機器を探す」で未登録候補 `vertfx-5.local` を含めて候補表示できる。

4. 別ターミナルから CLI（`dfarm`）を試す。起動ログに出力された JWT パスを使う。
   - 初期状態では `vertfx-pi` タグの 4 台すべてが非空きのため、そのまま `acquire --tag vertfx-pi` を実行すると順番待ち（終了コード `3`）になる。
   - 貸出から返却まで通す場合は、Web UI の「＋ デバイスを追加」→「機器を探す」で未登録候補 `vertfx-5.local` を選び、タグ `demo` を付けて登録してから次を実行する（順番待ちの `vertfx-pi` に奪われない）。

```bash
export DEVICE_FARM_SERVER_URL=http://127.0.0.1:8080
export DEVICE_FARM_JWT_FILE=<起動ログの CLI JWT のパス>

go run ./cmd/dfarm list --json
acq=$(go run ./cmd/dfarm acquire --app demo --branch feat/sample --tag demo --json)
echo "$acq"
lease_id=$(echo "$acq" | jq -r '.lease.id')
lease_secret=$(echo "$acq" | jq -r '.lease_secret')
# ポート番号は起動ログの echo port に合わせる
go run ./cmd/dfarm forward "$lease_id" 2222:<echo_port> --secret "$lease_secret"
go run ./cmd/dfarm renew "$lease_id" --secret "$lease_secret" --json
go run ./cmd/dfarm release "$lease_id" --secret "$lease_secret" --json
```

## CLI 終了コード

| コード | 意味 |
| --- | --- |
| `0` | 成功 |
| `1` | 一般エラー / 通信エラー / サーバーエラー |
| `2` | 引数・設定エラー |
| `3` | 空きなし（順番待ち登録済み） |
| `4` | 認証・認可エラー（401 / 403） |
| `5` | 貸出の失効・無効・競合（404 / 409 / 410） |
| `130` | シグナルによる中断 |

## テストと検証

```bash
# Go 単体・依存方向・設定一致・E2E 通しテスト
go test -race ./...

# PostgreSQL 実物試験（initdb/pg_ctl が PATH にある場合は自動で一時 DB を起動する）
nix shell nixpkgs#postgresql -c env REQUIRE_POSTGRES_TEST=1 go test -race -v ./internal/infra/postgres/...

# 既存の PostgreSQL を使う場合は TEST_POSTGRES_DSN を指定する
TEST_POSTGRES_DSN="postgres://dfarm:password@127.0.0.1:5432/dfarm_test?sslmode=disable" REQUIRE_POSTGRES_TEST=1 go test -race ./internal/infra/postgres/...

# フォーマット・静的検査・バイナリのビルド
gofmt -l .
go vet ./...
go build ./cmd/server ./cmd/relay ./cmd/dfarm

# フロントエンド型検査・ビルド
(cd frontend && bun run build)

# k8s マニフェスト検証（ローカル）
kustomize build k8s/overlays/prod | kubeconform -strict -summary
./k8s/lint.sh
```

`CI` または `REQUIRE_POSTGRES_TEST` が設定されている場合、`TEST_POSTGRES_DSN` も `initdb`/`pg_ctl` も無ければ PostgreSQL 試験はスキップせず失敗にする。

## 必須設定と環境変数

必須環境変数が欠落している場合や、`config/policy.yaml` / `config/callers.yaml` が空・不正な場合は、既定値で続行せず起動エラーにする。

### 予約サーバー（`cmd/server`）

- `POSTGRES_DSN`: PostgreSQL 接続文字列
- `POLICY_CONFIG_PATH`: `policy.yaml` のパス
- `CALLERS_CONFIG_PATH`: `callers.yaml` のパス
- `SPIFFE_JWKS_URL`: SPIRE OIDC Discovery Provider の JWKS URL
- `SPIFFE_JWT_AUDIENCE`: 受け側の期待 `aud`（本番例: `device-farm`）
- `RELAY_JWT_FILE`: 中継役へ提示する JWT-SVID ファイルのパス（毎回読み込み）
- 任意: `LISTEN_ADDR`（既定 `:8080`）、`LEASE_IDLE_TTL`（既定 `60m`）、`QUEUE_WAIT_TTL`（既定 `5m`）、`QUEUE_CLAIM_TTL`（既定 `2m`）、`HEALTH_CHECK_INTERVAL`（既定 `30s`）、`RECONCILE_INTERVAL`（既定 `5s`）、`RELAY_URL_OVERRIDE`、`STATIC_DIR`

### 中継役（`cmd/relay`）

- `POLICY_CONFIG_PATH`: `policy.yaml` のパス
- `SPIFFE_JWKS_URL`: JWKS URL
- `SPIFFE_JWT_AUDIENCE`: 中継役の期待 `aud`（本番例: `device-farm-relay`）
- `ALLOWED_SERVER_SPIFFE_IDS`: カンマ区切りの許可サーバー SPIFFE ID（例: `spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server`）
- `MDNS_SCAN_CIDR`: 5353/udp 一斉問い合わせの対象 CIDR（`allowed_cidrs` 内に収まる必要がある）
- 任意: `LISTEN_ADDR`（既定 `:8090`）、`MDNS_PORT`（既定 `5353`）、`MDNS_TIMEOUT`（既定 `3s`）、`DIAL_TIMEOUT`（既定 `5s`）、`NETWORK_NAME`（既定 `lan`）

## 導入に要る設定（nuage-cluster 側）

本リポジトリは `nuage-cluster` や `vertfx` を変更しない。本番導入時は `nuage-cluster` 側で次を設定する。

1. **Argo CD 登録と Secret**
   - `manifests/apps/multi-repo-deploy.yaml` に `nuage-device-farm`（`k8s/overlays/prod`）を登録する。
   - Namespace `nuage-device-farm` に PostgreSQL 用の Secret `device-farm-postgres-secret`（キー: `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`）を SOPS 経由で用意する。
2. **SPIRE の身元登録（`manifests/apps/spire/`）**
   - 予約サーバー Pod 用 `ClusterSPIFFEID`: `spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server`（ServiceAccount `device-farm-server`）。`spiffe-helper` サイドカーが `aud: device-farm-relay` の JWT-SVID を `/run/spiffe/jwt/relay.jwt` へ書き出す。
   - CLI（`atelier`）用 `ClusterStaticEntry`: `spiffe://nuage/host/atelier/device-farm`（`spiffe-helper` が `aud: device-farm` の JWT-SVID を書き出す）。
3. **`egress-gateway`（NixOS）への `relay` 配置と経路**
   - `nuage-cluster/nix/flake.nix` の input に `nuage-device-farm` を追加し、`packages.x86_64-linux.relay` を動かす systemd ユニットを追加する。
   - `relay` は `192.168.1.0/24` 向けの 5353/udp と許可ポート（22, 8787）へだけ到達できればよい。
   - 予約サーバー（k8s）から `egress-gateway` の `relay_url`（`config/policy.yaml` と `k8s/base/policy.yaml` で一致させる）へ届く経路を開ける。
4. **Ingress / アクセス制限**
   - Web UI はログインなしのため、`device-farm.wpcapp.net` は家の LAN と Tailscale からのみ開ける前提で LB / Ingress を制限する。
5. **`atelier` への CLI 配置**
   - `packages.<system>.dfarm` を `atelier`（必要なら Mac）へ導入する。
