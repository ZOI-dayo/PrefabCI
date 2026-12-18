# PrefabCI

GitHub および Gitea に対応した、セルフホスト型の Unity CI ランナー、および成果物配信ポータルです。

PR作成時・main更新時に自動で WebGL/Windows/macOS/Linux 向けのビルドを行い、 WebGL 形式での配信、および各 OS のビルドを公開するポータルを提供します。

---

## 利用方法

### 1. CI 用 VM の準備
- 推奨スペック目安：8 vCPU、8 GB RAM、100+ GB ディスク
  - 並列でのビルドをサポートする場合、より多くのリソースが必要です
- SSHで接続できる必要があります
- Ubuntu 26.04 での動作を確認しています
- コントロールホスト要件: `ansible`（`ansible.posix` コレクション含む）、`node` 22+、`pnpm` 10+
- ビルド対象 VM 要件: `golang-go` 1.22+（Playbook により自動導入）

### 2. Ansible 変数の設定

SSH 接続の設定 ( `inventory.ini` ) およびビルドのための設定 ( `unity_ci.yml` ) を作成する必要があります

```bash
cp inventory.ini.example inventory.ini
cp group_vars/unity_ci.yml.example group_vars/unity_ci.yml
```

`inventory.ini` と `group_vars/unity_ci.yml` で主に以下を設定してください:
- `ci_domain`: ドメイン名 (PR コメントでのリンク投稿に利用)
- `ci_provider`: `"github"` または `"gitea"`
- `ci_api_url`: Gitea の `/api/v1` URL、または `https://api.github.com`
- `ci_pat_file`: CI VM 上で Read-only PAT を配置するパス
- `ci_user`, `ci_group`: CI の実行を行うユーザー・グループ

### 3. フロントエンドのビルドと Ansible Playbook の適用

```bash
cd web && pnpm install && pnpm build && cd ..
ansible-playbook playbook.yml
```

### 4. Runner・認証情報の登録（CI VM 上）

#### GitHub の場合

1. 以下の権限を持った Fine-grained PAT を発行してください
  - 対象レポジトリへの Repository access
  - Actions (Read-only)
  - Metadata (Read-only, 自動付与)
2. 1 で作成した PAT を、 `unity_ci.yml` の `ci_pat_file` に設定したパスに保存してください
  - 権限は `chmod 0600` としてください
3. GitHub のレポジトリ設定画面から、self-hosted Runner の登録を進めてください
```bash
cd /opt/actions-runner
curl -o actions-runner-linux-x64-<version>.tar.gz -L https://github.com/actions/runner/releases/download/v<version>/actions-runner-linux-x64-<version>.tar.gz
tar xzf ./actions-runner-linux-x64-<version>.tar.gz
./config.sh --url https://github.com/<owner-or-org> --token <TOKEN> --labels unity
sudo ./svc.sh install ciadmin && sudo ./svc.sh start
```

#### Giteaの場合

1. 以下の権限を持ったアクセストークンを発行してください
  - `read:repository`
2. 1 で作成したアクセストークンを、 `unity_ci.yml` の `ci_pat_file` に設定したパスに保存してください
  - 権限は `chmod 0600` としてください
3. Gitea の Actions Runner を配置します
```bash
curl -fsSL -o /tmp/gitea-runner \
  "https://dl.gitea.com/gitea-runner/<version>/gitea-runner-<version>-linux-amd64"
sudo install -m 0755 /tmp/gitea-runner /usr/local/bin/gitea-runner
rm -f /tmp/gitea-runner

sudo mkdir -p /var/lib/gitea-runner
sudo chown ciadmin:ciadmin /var/lib/gitea-runner

cd /var/lib/gitea-runner
sudo -u ciadmin gitea-runner register \
  --no-interactive \
  --instance https://git.example.com \
  --token <RUNNER_REGISTRATION_TOKEN> \
  --name unity-ci-vm \
  --labels "ubuntu-latest:docker://docker.gitea.com/runner-images:ubuntu-latest,unity:docker://unity-ci/runner-base:latest"
```
4. Runner をサービス化します
```bash
sudo tee /etc/systemd/system/gitea-runner.service >/dev/null <<'EOF'
[Unit]
Description=Gitea Actions runner
Documentation=https://gitea.com/gitea/runner
After=network-online.target docker.service
Wants=network-online.target docker.service

[Service]
Type=simple
User=ciadmin
Group=ciadmin
WorkingDirectory=/var/lib/gitea-runner
Environment=HOME=/var/lib/gitea-runner
ExecStart=/usr/local/bin/gitea-runner daemon --config /etc/gitea-runner/config.yaml
Restart=always
RestartSec=5s
KillMode=mixed
TimeoutStopSec=180s

[Install]
WantedBy=multi-user.target
EOF

sudo systemctl daemon-reload
sudo systemctl enable --now gitea-runner.service
```

### 5. Unity Personal ライセンス（`UnityEntitlementLicense.xml`）の取得

Dockerが使える環境で以下を実行し、ライセンスを取得します

```bash
docker run --rm -it unityci/editor:ubuntu-<任意の version>-base-3 bash -c '
  unity auth login --no-banner --insecure-storage &&
  unity license activate --personal --accept-eula --no-banner &&
  base64 -w0 ~/.config/unity3d/Unity/licenses/UnityEntitlementLicense.xml && echo
'
```

出力された Base64 文字列を、Gitea / GitHub のレポジトリ（または組織）Secret に `UNITY_LICENSE_XML` として登録してください
（※ Personal ライセンスのオフライン有効期限は 30 日であり、更新が必要です）

### 6. 各 Unity レポジトリへのワークフロー追加

1. レポジトリの Secret に `UNITY_LICENSE_XML` が登録されていることを確認します。
2. `examples/workflows/`（`gitea-build.yml` または `github-build.yml`）を参考に、対象レポジトリの `.gitea/workflows/` または `.github/workflows/` へ配置します。
   - 出力ファイル名を変えたい場合はワークフロー環境変数 `APP_NAME` を指定できます（未指定時はリポジトリ名）。
   - `pull_request` の `types: [closed]` で `unity-ci-ctl cleanup-pr` を実行すると、マージ/クローズ済み PR の WebGL プレビュー（`pr-<N>/`）とデスクトップ ZIP（`downloads/<N>/`）を自動削除できます。
3. Push または PR を作成すると、ビルド実行後にポータルへ自動的に表示されます。

### 7. 運用・トラブルシューティングメモ

- **成果物の保持上限（ディスク枯渇対策）**:
  - PR 番号のディレクトリだけが間引き対象です。`main`・タグ・ブランチ名のディレクトリは削除されません。
  - `CI_KEEP_DOWNLOAD_REFS`（既定 `10`）: `downloads/<PR番号>/` に残す PR の数。1 PR あたり約 1 GB のため、ここが主な増加要因です。
  - `CI_KEEP_PR_PREVIEWS`（既定 `5`）: WebGL プレビュー `pr-<N>/` に残す PR の数。
  - いずれも `group_vars/unity_ci.yml` の `ci_keep_download_refs` / `ci_keep_pr_previews` で変更し、Playbook 再実行で Runner へ反映されます。直近ビルドした PR は上限を超えていても保護されます。
  - 注意: PR ビルドは `GITHUB_REF_NAME` が PR 番号になる仕様のため、数字のみのブランチ名・タグ名は PR とみなされて間引き対象になります。
  - 既に溜まっている分は次回ビルド時に間引きされます。即時削除したい場合は対象ディレクトリを手動で削除してください。
- **サービスログの確認**:
  - ポータル API / WebSocket サーバー: `sudo journalctl -u unity-ci-status -f`
  - Gitea Runner: `sudo journalctl -u gitea-runner -f`
  - Nginx エラーログ: `sudo tail -f /var/log/nginx/error.log`
- **Cloudflare Tunnel（`cloudflared`）併用時**:
  - `cloudflared.service` が導入済みの場合、Playbook 実行時に自動有効化されます。ポータル前面の認証（Cloudflare Access 等）は Tunnel / プロキシ側で設定してください。

---

## ディレクトリ構成

```text
PrefabCI/
├── ansible.cfg
├── inventory.ini.example          # インベントリ雛形（コピーして inventory.ini を作成）
├── group_vars/
│   └── unity_ci.yml.example       # 環境変数雛形（コピーして unity_ci.yml を作成）
├── playbook.yml                   # 冪等なサーバーセットアップ・デプロイ定義
├── templates/                     # Nginx, runner, systemd, Dockerfile テンプレート
├── examples/workflows/            # Gitea / GitHub Actions 用ワークフロー例
├── web/                           # Svelte 5 + Vite フロントエンドソース
└── files/unity-ci-ctl/            # Go ソース + 埋め込み済み dist/ および CIBuild.cs
```

---

## 利用上の注意点

- **ポータルおよび成果物のアクセス制御**:
  - 初期設定では Nginx がポータル・ビルドログ・WebGL/デスクトップ成果物を認証なしで公開します
  - プライベートレポジトリをビルドする場合は、`ci_domain` の前段に認証を設定してください
- **公開レポジトリでの利用時の注意**:
  - セルフホストランナーはビルド VM 上で任意のワークフローコードを実行し、同一ランナーを共有するレポジトリ間では `DEPLOY_ROOT` や `CACHE_ROOT` も共有されます
  - 公開 GitHub レポジトリで運用する場合は、外部 Fork PR のワークフロー実行にメンテナ承認を必須にし、同一ランナーで機密情報の含まれるレポジトリと信頼できないレポジトリを処理することは避けてください

## ライセンス

本プロジェクトは [MIT License](./LICENSE) の元で配布されています
本ソフトウェアの使用等に起因するいかなる請求・損害・責任についても、作者および著作権者は一切の責任を負いません
