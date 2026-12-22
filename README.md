# tolo-edge-bridge

観測ページとカメラの間の WebRTC シグナリングを仲介するサービス（`tolo.edgebridge.v1`）  
シグナリングに使う Firestore の文書を管理し、文書を読み書きするためのカスタムトークンを発行する。映像は中継しない  
Service Gateway を経由せずに直接呼び出す  
仕様は [docs/edge_bridge_spec.md](docs/edge_bridge_spec.md) にある

## 開発

### セットアップ

mise を使用して開発環境をセットアップする  
`mise install` の後処理で lefthook の pre-commit フック（シークレット検出と golangci-lint）が導入される

```bash
mise trust
mise install
task proto
```

### テストと lint

```bash
go build ./...
go test ./...
golangci-lint run
```

Firestore エミュレータに対する結合テスト（`internal/infra/firestore` の `TestEdgeRepositoryFirestoreEmulator*`）は `FIRESTORE_EMULATOR_HOST` を設定したときだけ実行され、未設定ならスキップされる。`docker compose up -d firebase-emulator` でエミュレータを起動してから、ホストから次のように実行する。

```bash
FIRESTORE_EMULATOR_HOST=localhost:8081 go test ./internal/infra/firestore -run Emulator -count=1
```

### Docker Compose での起動

Docker Compose で開発サーバーと Firestore エミュレータを起動できる

```bash
docker compose up --build
```

もしくは
```bash
task up:build
```

サーバーは `http://localhost:8080` で待ち受ける（停止は `task down`）

`fakeidp`（`http://localhost:8082`）は tolo-service-gateway の開発専用の偽 IdP で、`POST /token` の本文をそのまま claim にした `event_access` を検証なしで発行する  
compose は tolo-service-gateway の git リポジトリをビルドコンテキストにして、コミットを固定した `fakeidp` ターゲットをビルドする

`server` は compose の中で次につなぐ

- Firestore エミュレータ（`FIRESTORE_EMULATOR_HOST=firebase-emulator:8080`、プロジェクト `demo-tolo`）
- Firebase Auth エミュレータ（`FIREBASE_AUTH_EMULATOR_HOST=firebase-emulator:9099`）。カスタムトークンは署名なしで発行する
- `fakeidp` の鍵（`IDP_JWKS_URL=http://fakeidp:8080/oauth2/jwks`）。`console-ui` を console 役、`edge-page` を edge 役の client として受理する

エミュレータは `firebase-emulator/` の Dockerfile からビルドし、ホストへは Firestore を `localhost:8081`、Firebase Auth を `localhost:9099`、Emulator UI を `http://localhost:4000` で公開する  
ホストの 8080 番はサーバーが使うので、Firestore は 8081 番にずらしている

シグナリング文書のセキュリティルールは `firebase-emulator/firestore.rules` にあり、同じディレクトリの `firebase.json` が参照する  
Firestore エミュレータはこのルールを読み込んで適用するので、`Authorization: Bearer owner`（Admin SDK 相当）以外の要求はルールに従う  
エミュレータとルールはこのリポジトリ専用で、置くのは Edge Bridge Service のシグナリング文書のルールだけである。tolo-realtime、tolo-web、tolo はそれぞれ自分の `firebase-emulator/` を持つ

### シナリオテスト（runn）

[runn](https://github.com/k1LoW/runn) の runbook `scripts/dev/runbooks/signaling.yml` で、compose で起動したサーバーとエミュレータを通しで確認する  
runn はホストに入れず、compose の `runn` サービス（profile `runn`）としてコンテナで動かす

```bash
task runn
```

runbook はエミュレータのデータを消し、`fakeidp` からトークンを得てから、次を確かめる

- console 役の `event_access` を付けた `RequestConnection` が session ID を返し、トークンの `tenant_id` と `event_id` に従う `tenants/{tenantId}/events/{eventId}/edgeDevices/{edgeDeviceId}/sessions/{sessionId}` に `status: "requested"` と `createdAt` が書き込まれる
- トークンがない要求は `unauthenticated` になる
- edge 役（観測ページ、ESP カメラ）のトークンでの `RequestConnection` は `permission_denied` になる
- 受理しない `client_id` のトークンは `permission_denied` になる
- 空の `edge_id` は `invalid_argument` になる
- 観測ページ、ESP カメラ（`events.stream`）、管理 UI、接続用 client の `event_access` を付けた `IssueFirestoreToken` がカスタムトークンを返し、Auth エミュレータの `signInWithCustomToken` でサインインできる。サインインしたユーザーの uid はトークンの `sub` で、カスタムクレームに `tenant_id`、`event_id`、`peer_role`、`expires_at`、`token_use`（`signaling`）を持ち、`expires_at` はレスポンスの `expires_at` と同じ時刻を指す
- 観測ページと ESP カメラのトークンは `event_access` の `edge_device_id` をカスタムクレームに写し、`edge_device_id` を欠く edge 役のトークンは `permission_denied` になる
- 接続用 client の `RequestConnection` と `IssueFirestoreToken` は、`event_access` の `edge_device_id` が必須で、要求の `edge_device_id` と完全一致する場合だけ許可する。欠落・別カメラの要求は `permission_denied` になり、セッション作成やトークン発行には進まない。BFF は接続先カメラに束縛した `event_access` を発行する必要がある
- 接続用 client の `IssueFirestoreToken` は要求の `edge_device_id` と `session_id` を必須とし、対象セッションが存在してエッジ端末とイベントに属することを確かめる。欠落、形式不正、存在しないセッション、別のエッジ端末のセッションは `permission_denied` になる。管理 UI の console トークンも、要求に `edge_device_id` と `session_id` の両方があればそのセッションに束縛したトークンを得る。片方だけなら `permission_denied`、どちらもなければ従来どおりイベント全体のトークンを得る
- 接続用 client と束縛を指定した管理 UI のカスタムトークンは `edge_device_id` と `session_id` を持ち、観測ページと ESP カメラのトークンは `edge_device_id` だけを持つ。束縛を指定しない管理 UI のトークンはどちらも持たない
- トークンがない `IssueFirestoreToken` は `unauthenticated`、受理しない `client_id` のトークンは `permission_denied` になる
- サインインで得た ID トークンを Firestore エミュレータの REST API に付けて、セキュリティルールを確かめる
  - edge 役と console 役は自分のセッションと signals を読める
  - signals は、`from` が自分の役割で、フィールドが `from`、`payload`、`createdAt` だけで、`createdAt` がサーバー時刻（`REQUEST_TIME`）のときだけ作れる
  - カスタムトークンに `edge_device_id` がある場合はパスの `edgeDeviceId`、`session_id` がある場合はパスの `sessionId` と一致する必要があり、一致しないパスの読み書きと削除は拒否される
  - 管理 UI の console トークンはイベント全体の sessions/signals を扱える
  - console 役は束縛されたセッションと signals を削除できる
  - `from` の不一致、余分なフィールド、クライアントが決めた `createdAt`、signals の更新、セッションの作成と更新、edge 役による削除、別の tenant や event のパス、トークンなし、`expires_at` を過ぎたトークン、`token_use` が `signaling` でないトークン、コレクショングループクエリは拒否される
- `edge_device_id` を持たない旧 edge トークンは、自端末・別端末の sessions/signals の読み取りと signals の作成を拒否される。束縛のない console トークンは引き続きイベント全体を扱える
- signals の読み取り・作成・削除には親セッションの存在が必要になる。親削除後も signals 文書は残るが、edge・console・接続用 client による既存 signals の読み取り、新規作成、削除は拒否される
- `expires_at` を過ぎたトークンはサーバーが発行しないので、runbook が edge 役の ID トークンの claim を写して `expires_at` を過去にした署名なし（`alg: none`）の JWT を作り、エミュレータに渡す。`token_use` が別の値のトークンも同じ方法で作る

### ESP32 カメラ（`events.stream`）

`esp-edge-device` の ESP32-S3 ファームウェアは、IdP の Device Authorization Grant で得た `event_access` を使い、このサービスを直接呼ぶ  
この `event_access` は `client_id` が `CAMERA_CLIENT_ID`、scope が `events.stream` で、`edge_device_id` を持つ  
ファームウェアは起動時に `IssueFirestoreToken` を呼び、自分の `edge_device_id` に束縛された Firebase Auth のカスタムトークンを受け取る  
その後は Firestore の `sessions` / `signals` を REST でポーリングして SDP を交換する

観測ページからカメラへの接続は `CONNECTION_CLIENT_ID` の接続用 client が行う  
接続用 client は、BFF が接続先カメラの `edge_device_id` に束縛して発行した `event_access` を使い、`RequestConnection` で作った `session_id` と接続先の `edge_device_id` を `IssueFirestoreToken` に渡す  
手順は `esp-edge-device/docs/tolo-edge-bridge-20261102.md` を参照する

### 古いセッションの掃除

`RequestConnection` は新しいセッションを作った後に、同じ `edge_device_id` 配下で `createdAt` が 5 分より古いセッション文書と、その `signals` サブコレクションを削除する

- ちょうど 5 分前のセッションと、他のクライアントが同時に作成した新しいセッションは残す
- 5 分のしきい値は、ファームウェアとモックが古いセッションを無視する基準とそろえている
- 1 回の `RequestConnection` で掃除するのは、セッションが古い順に最大 10 件、signals が合計で最大 1000 件である。残りは次回の呼び出しに回す
- セッションごとに signals を Firestore の 500 書き込み上限以下のバッチで削除してから、セッション文書を削除する
- signals の一覧取得か削除に失敗したセッションは文書を残し、他のセッションの掃除を続ける
- 削除は best-effort で、失敗しても新しいセッション ID を返し、tenant・event・edge・session とエラーを警告ログに残す

### RPC の認可

すべての RPC は、本文を読む前に `Authorization: Bearer` の `event_access` を検証し、`client_id` から役割を決める

- `RequestConnection` は console 役だけが呼べる
- `IssueFirestoreToken` は edge 役と console 役が呼べ、Firebase Auth のカスタムトークンを返す

カスタムトークンの uid は `event_access` の `sub` で、カスタムクレームに `tenant_id`、`event_id`、役割（`peer_role`）、`exp`（`expires_at`、UNIX 秒）、用途（`token_use`、`signaling`）を持つ  
`edge_device_id` と `session_id` は、役割ごとに次のように決まる

- edge 役では、`event_access` の `edge_device_id` を写す
- 接続用 client と、束縛を指定した管理 UI の console トークンでは、要求の `edge_device_id` と `session_id` を検証して写す
- 束縛を指定しない管理 UI の console トークンは、どちらも持たない

エラーコードは [docs/edge_bridge_spec.md](docs/edge_bridge_spec.md) のエラー節のとおり

### 環境変数

| 環境変数 | デフォルト | 内容 |
| --- | --- | --- |
| `SERVER_ADDR` | `:8080` | 待ち受けるアドレス |
| `FIRESTORE_PROJECT_ID` | なし（必須） | 接続する Firestore の GCP プロジェクト ID。Firebase Auth のカスタムトークンも同じプロジェクトで発行する。未設定ならサーバーは起動しない |
| `FIRESTORE_EMULATOR_HOST` | なし | 設定すると Firestore クライアントが本番ではなくそのホストのエミュレータに接続する（クライアントライブラリの標準の挙動）。本番では設定しない |
| `FIREBASE_AUTH_EMULATOR_HOST` | なし | 設定すると Firebase Admin SDK がそのホストの Auth エミュレータ向けに、署名なし（`alg: none`）のカスタムトークンを発行する（SDK の標準の挙動）。本番では設定しない |
| `IDP_ISSUER` | なし（必須） | `event_access` に要求する `iss`。未設定ならサーバーは起動しない |
| `IDP_AUDIENCE` | なし（必須） | `event_access` に要求する `aud`（バックエンド API 全体の論理 audience。例 `backend-api`。Service Gateway と同じ値） |
| `IDP_JWKS_URL` | なし（必須） | IdP の JWKS の絶対 HTTP URL。鍵は 5 分キャッシュし、未知の `kid` は 30 秒に 1 回まで即時に再取得する |
| `CONSOLE_CLIENT_ID` | なし（必須） | console 役（管理 UI）として受理する `client_id`。要求に `edge_device_id` と `session_id` の両方を指定したときだけそのセッションに束縛し、指定がなければイベント全体のカスタムトークンを得る |
| `EDGE_CLIENT_ID` | なし（必須） | edge 役（観測ページ）として受理する `client_id`。`event_access` の `edge_device_id` が必須 |
| `CAMERA_CLIENT_ID` | `esp-camera` | edge 役（ESP カメラ）として受理する `client_id`。`event_access` の `edge_device_id` が必須 |
| `CONNECTION_CLIENT_ID` | `observation-connection` | console 役（観測ページの接続用 client）として受理する `client_id`。`event_access` の `edge_device_id` が必須で、両 RPC の要求値と完全一致する必要がある。`IssueFirestoreToken` では `session_id` も必須 |
| `LOG_LEVEL` | `info` | ログに出力する最小レベル。`debug`／`info`／`warn`（`warning` も同義）／`error`／`critical` を取り、未知の値ならサーバーは起動しない |
| `GOOGLE_CLOUD_PROJECT` | なし | 設定するとログの `logging.googleapis.com/trace` を `projects/<project>/traces/<trace_id>` 形式にし、Cloud Logging でトレースと相関させる。未設定なら素のトレース ID を出力する |
| `OTEL_EXPORTER_OTLP_ENDPOINT` / `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | なし | どちらかを設定したときだけ OTLP/HTTP で span を export する。未設定ならトレーシングは無効 |
| `OTEL_SERVICE_NAME` | `tolo-edge-bridge` | トレースの `service.name` |

`CONSOLE_CLIENT_ID`、`EDGE_CLIENT_ID`、`CAMERA_CLIENT_ID`、`CONNECTION_CLIENT_ID` はすべて異なる値でなければならず、重複は設定エラーになる

ヘッダ・TLS・タイムアウトなどその他の `OTEL_EXPORTER_OTLP_*` は exporter がそのまま解釈する  
ログは標準出力へ 1 行 1 件の JSON で書き出す

Firestore の認証とカスタムトークンの署名は、Application Default Credentials に従う。認証情報がなければサーバーは起動しない  
サービスアカウントの鍵ファイルがない環境（Cloud Run など）では Admin SDK が IAM の `signBlob` で署名するため、実行サービスアカウントに `roles/iam.serviceAccountTokenCreator` が必要になる

### トレースの確認（Jaeger）

監視スタックはオーバーライドファイル `compose.o11y.yml` を重ねたときだけ有効になる  
Jaeger が起動し、`server` に OTLP エクスポート用の環境変数（`OTEL_EXPORTER_OTLP_ENDPOINT` など）がセットされる

```bash
docker compose -f compose.yml -f compose.o11y.yml up --build
```

もしくは
```bash
task up:build:o11y
```

Jaeger UI は `http://localhost:16686`（停止は `task down:o11y`）

### connect-es の生成

connect-es の生成（`task proto:gen:es`）はリリース時に CI で行う  
ローカルで実行する場合は `clients/connect-es` の依存（`npm i`）を導入する必要がある

## proto アーティファクトの利用

`.proto` は [ORAS](https://oras.land) で OCI アーティファクト化され、GitHub Container Registry に公開される  
アーティファクト名: `ghcr.io/<owner>/<repo>-proto`

### 取得（pull）

[ORAS CLI](https://oras.land/docs/installation) が必要（mise でも導入される）

```bash
# 出力先ディレクトリに proto を展開（ディレクトリ構造が復元される）
oras pull ghcr.io/<owner>/<repo>-proto:latest -o proto
```

取得した `.proto` は `buf` や `protoc` の入力としてそのまま利用できる
