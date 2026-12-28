# nuage-device-farm 開発ルール

## 概要

実機（Raspberry Pi など）と常設 VM を予約・貸出し、借りた台へ TCP を中継するリポジトリである。

## アーキテクチャ（層分け）

Go バックエンドは `nuage-workspace/docs/backend-architecture.md` に準拠する。

- `internal/domain/` — 純粋なドメイン型・ポリシー検証。他 `internal` や外部依存を import しない。`json` / `db` タグを付けない。
- `internal/usecase/` — サーバー・中継役の操作と port（interface）。標準ライブラリと `internal/domain` のみ import 可。
- `internal/adapter/` — HTTP / WebSocket / バッチの入口と DTO。`internal/infra` を import しない。
- `internal/infra/` — PostgreSQL / SPIFFE / mDNS / TCP ダイヤラ / 中継役クライアント / メモリストア。`internal/adapter` を import しない。
- `internal/config/` — 環境変数と `policy.yaml` / `callers.yaml` の読み込み・必須検証。
- `internal/cli/` — 利用者向け CLI（`dfarm`）。
- `cmd/` — 配線のみ（`server`, `relay`, `dfarm`, `devstack`）。

依存方向・JSON タグ禁止・`usecase` 純粋性は `internal/arch_test.go`（`go test ./...`）で機械検証する。

## ポリシーと k8s 設定の同期

- 接続先範囲・デバイスタイプごとの許可ポート・許可呼び出し元の正本は `config/policy.yaml` と `config/callers.yaml` である。
- `k8s/base/policy.yaml` と `k8s/base/callers.yaml` は Kustomize 用コピーであり、`internal/config/config_test.go` で一致を検証する。変更時は両方を更新する。

## よく使うコマンド

```bash
go test -race ./...
go build ./cmd/server ./cmd/relay ./cmd/dfarm
(cd frontend && bun run build)
kustomize build k8s/overlays/prod | kubeconform -strict -summary
./k8s/lint.sh
```

## 制約

- 実機（`192.168.1.125` など）・本番 k8s・SPIRE・DB に触らない。
- 秘密情報をコミットしない。
- ドキュメントとコメントは日本語の、である・する調で書く。Web UI の画面文言は、です・ます調にする。
- Web UI は `@nuage/ui` とトークン変数のみを使い、生カラー直書きや `@media (hover: hover)` 外の `:hover` を入れない。
