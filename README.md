# Gitrepo

一个 Git 地址，同时备份到 GitHub、GitLab 和自建 Git。

部署 Gitrepo，在里面填好各平台的凭据，然后把代码 `git push` 到 Gitrepo 给你的地址。Gitrepo 把代码存进自己的仓库（Hub），再用你配置的凭据把每个分支和标签推到所有镜像远端。哪个远端出问题只影响它自己；有人绕过 Gitrepo 直接改了镜像，Gitrepo 会告警，不会悄悄覆盖。

```
           git push                       force-with-lease
 开发者 ───────────────▶  Gitrepo (Hub)  ─────────────────▶  GitHub   acme/demo
 CI    ◀─────────────── git.example.com ─────────────────▶  GitLab   acme-group/demo
           git clone        │   ▲           ─────────────────▶  自建 Git backup/demo
                            ▼   │
                    pre-receive  post-receive
                    (策略检查)   (排队同步，回显结果)
```

- **一个地址**：`https://git.example.com/<org>/<repo>.git`，第一次 push 自动建仓。
- **凭据只填一次**：每个平台账号是一个 *target*；用 *binding* 声明"这个组织（或全部组织）的新仓库都备份到哪些 target"。GitHub 和 GitLab 上的镜像仓库由 Gitrepo 通过 API 自动创建。
- **push 时就看到结果**：每个镜像同步成功与否，直接以 `remote:` 行显示在 `git push` 的输出里。
- **不静默覆盖**：每次推送都带 `--force-with-lease`。Gitrepo 只覆盖自己推过的内容（或能快进的内容）；镜像上出现别人的提交时标记为"分叉"并告警，其他分支照常同步。
- **留有后悔药**：Hub 上被强推覆盖或删除的 ref、被覆盖前的镜像分叉内容，都保存在隐藏的 `refs/backup/<时间>/…` 下（默认保留 30 天），可以一键恢复成分支。不小心推上去的密钥也能彻底清除。
- **谁做了什么都有记录**：审计日志记下每一次凭据改动、token 签发、清除备份和每一次 push（含强推），包括操作者和来源地址。
- **在入口挡住注定失败的 push**：单文件大小上限取所有镜像中最严的（GitHub 是 100 MiB），超限的 push 在 Hub 就被拒绝，不会在某个镜像上一直失败。
- **出事会通知**：分叉、连续失败、恢复、凭据即将过期、同步完成（带 ref 和 SHA，可用来触发下游构建）都可以推送到带签名的 webhook，或直接推到 Slack、企业微信、飞书、钉钉。
- **Release 也只发一次**：说明和附件在 Gitrepo 上发布，自动同步到 GitHub、GitLab、Gitea/Forgejo、Gitee 的 Release，CI 用仓库级的 write token 即可。
- **常用的都支持**：HTTPS 和 SSH、Git LFS、Web 控制台、从已有镜像一键导入或恢复、整实例在线快照与恢复、源码包下载、bundle-uri 首次克隆加速。支持的平台有 GitHub、GitLab、Gitea/Forgejo、Gitee，以及任意 Git 服务器。

## 快速开始

### 1. 启动

安装：从 [GitHub Releases](https://github.com/QWQ-Inc/Gitrepo/releases) 下载对应平台的压缩包（含服务端 `gitrepo` 和命令行 `gr`，Linux / macOS，amd64 / arm64；Windows 只有 `gr.exe`），用 `SHA256SUMS` 校验；或者使用 Docker 镜像 `ghcr.io/qwq-inc/gitrepo`。

```bash
export GITREPO_SECRET_KEY=$(gitrepo keygen)      # 加密平台凭据的主密钥，务必备份
export GITREPO_ADMIN_TOKEN=$(openssl rand -hex 24)
export GITREPO_PUBLIC_URL=https://git.example.com
gitrepo serve                                     # 默认监听 :8080，数据在 ./data
```

Docker：

```bash
docker run -d --name gitrepo -p 8080:8080 -p 2222:2222 -v gitrepo-data:/data \
  -e GITREPO_SECRET_KEY="$(docker run --rm ghcr.io/qwq-inc/gitrepo:v0.1.0 keygen)" \
  -e GITREPO_ADMIN_TOKEN="$(openssl rand -hex 24)" \
  -e GITREPO_PUBLIC_URL=https://git.example.com -e GITREPO_SSH_LISTEN=:2222 \
  ghcr.io/qwq-inc/gitrepo:v0.1.0
```

`GITREPO_SECRET_KEY` 请另外保存一份（丢了就解不开已存的凭据）。也可以用 [`deploy/docker-compose.yml`](deploy/docker-compose.yml) 从源码构建：`docker compose -f deploy/docker-compose.yml up -d`。

镜像内置健康检查（`gitrepo healthcheck`）。

部署到 Kubernetes 或从 Git 仓库构建的容器平台时，在平台上设置以下几项（对应上面 `docker run` 里的参数）：

| 项目 | 设置 | 不设置会怎样 |
|---|---|---|
| `GITREPO_SECRET_KEY` | `gitrepo keygen` 或 `openssl rand -base64 32` 的输出，另外备份一份 | 启动失败：`no secret key: set GITREPO_SECRET_KEY` |
| `GITREPO_ADMIN_TOKEN` | 一个长随机串，如 `openssl rand -hex 24` | 能启动，但没法创建第一个账号，忘记密码时也没法找回 |
| `GITREPO_PUBLIC_URL` | 对外地址，如 `https://git.example.com` | 控制台上的克隆地址和 LFS 链接指向 `http://localhost:8080` |
| 数据盘 | 挂到 `/data`，只能单副本 | 仓库和数据库都在容器里，重启或重新部署后全部丢失 |
| 端口 | HTTP 8080；用 SSH 时另开 2222，并设 `GITREPO_SSH_LISTEN=:2222` | 平台不知道把流量转到哪个端口 |
| 健康检查 | HTTP `GET /healthz`，端口 8080 | 实例还没启动好就开始接收请求 |
| `GITREPO_TRUSTED_PROXIES`（可选） | 平台网关的地址或网段，逗号分隔，如 `10.0.0.0/8` | 审计日志和拉取地址看到的来源 IP 都是网关的，不是客户端的 |

部署完运行 `gr doctor`（`GITREPO_URL` 设为对外地址，`GITREPO_TOKEN` 设为管理令牌），检查对外地址、数据盘和工具是否都正常。

运行时依赖系统 `git`（≥ 2.31）；仓库用到 Git LFS 时还需要 `git-lfs`（Docker 镜像已自带）。生产环境请放在 TLS 反向代理后面。

打开 `https://git.example.com/` 进入 Web 控制台。第一次打开时，用管理令牌（`GITREPO_ADMIN_TOKEN`）证明身份，创建第一个账号，它就是管理员，以后用用户名和密码登录，见[账户](#账户用户名和密码)。之后的第 2～5 步都可以在控制台里完成。下面以 CLI 为例。

控制台支持浅色、深色和跟随系统（侧边栏底部切换），手机上也能用。它不加载任何外部资源，字体也打包在程序里，所以在内网或访问不了境外 CDN 的环境里显示效果一样。

### 2. 填入平台凭据（target）

```bash
export GITREPO_URL=https://git.example.com GITREPO_TOKEN=$GITREPO_ADMIN_TOKEN

# GitHub：fine-grained token，需要 Contents 写权限，自动建仓还需要 Administration 写权限
gr target add github --provider github --namespace acme --token-env GITHUB_TOKEN
# 或者用 GitHub App（推荐给组织，见下文）：不绑定个人，令牌每小时自动换新
gr target add github --provider github --namespace acme --app-id 123456 --private-key-file gitrepo.private-key.pem

# GitLab（gitlab.com 或自建）：access token，scope 为 api + write_repository
gr target add gitlab --provider gitlab --namespace acme-group --token-env GITLAB_TOKEN
gr target add corp-gitlab --provider gitlab --base-url https://gitlab.example.com --namespace infra --token-stdin < token.txt

# 自建 Gitea / Forgejo：access token，需要 repository 读写权限（在组织下建仓还需要 organization 写权限）
gr target add forgejo --provider gitea --base-url https://git.example.com --namespace backup --token-env FORGEJO_TOKEN

# Gitee：私人令牌勾选 projects 权限；git 用户名会自动从令牌查出
gr target add gitee --provider gitee --namespace acme --token-env GITEE_TOKEN   # 单文件上限随套餐不同，可加 --max-file-size

# 任意 Git 服务器（没有 API，仓库需事先存在）
gr target add backup --provider generic \
  --url-template 'ssh://git@git.example.com/{namespace}/{name}.git' --namespace mirrors \
  --ssh-key-file ~/.ssh/gitrepo_mirror --known-hosts-file ./known_hosts

gr target check github             # 用平台 API 验证凭据
gr target check github --write     # 完整检查：在平台上建一个临时私有仓库，把同步和发布用到的写操作都试一遍，再删除它
```

`--write` 依次检查：建仓、上传 LFS 对象、推送分支和标签、设置默认分支和可见性、发布带附件的 Release 再删除，最后删除临时仓库（`gitrepo-check-<随机>`，在 target 的命名空间下）。它能在真正的仓库依赖这个凭据之前，确认它有 Gitrepo 需要的全部权限。删除仓库需要比镜像更大的权限（例如 GitHub 的 delete_repo），这一步失败不影响使用，命令会给出临时仓库的名字，请到平台上手动删除。控制台的"平台凭据"页面也有"写入检查"按钮。

凭据用 AES-256-GCM 加密后入库，不会出现在命令行参数、URL 或日志里。

凭据类型：访问令牌（各平台）、GitHub App（GitHub / GitHub Enterprise Server）、用户名加密码和 SSH 私钥（generic）。

**过期提醒**：GitHub 和 GitLab（15.5 及以上）的访问令牌会自动从平台读取过期时间。读取时机包括添加或更新凭据、`gr target check`、`gr doctor`，此外每天读取一次，所以在平台上延长了令牌也会跟着更新。临近过期时发出 `credential.expiring` 通知（见[通知](#通知)）。其它平台用 `--expires 2027-01-31` 手工设置；手工设置的日期优先，不会被读到的值覆盖，设为空（`--expires ''`）则恢复自动读取。换了新令牌而没有同时给日期时，旧的日期作废，重新读取。

#### 用 GitHub App 代替个人令牌

个人令牌属于某个人：人离职、令牌过期，镜像就断了，而且令牌的权限往往比需要的大。GitHub App 属于组织，Gitrepo 只保存 App 的私钥，每次需要时用它签一个 JWT，换取有效期一小时的安装令牌，缓存起来供 API 和 git 使用；剩余有效期不足 40 分钟时自动换新（比最长的操作，即 30 分钟的 Release 发布，更长）。

**一键创建（推荐）**：在控制台"平台凭据"页面点"一键创建 GitHub App"，填写凭据名称、组织（留空为个人账号）和 App 名称，然后：

1. 浏览器跳到 GitHub，确认创建 App。权限已经按下面的要求填好，不接收 webhook。
2. 接着选择安装到哪些仓库。选 **All repositories**，以后新建的镜像才在 App 的范围内。
3. 自动回到 Gitrepo，App ID、私钥和安装 ID 已保存为平台凭据，不用手动复制。

说明：
- `public_url` 必须是浏览器能访问到的地址（GitHub 会把浏览器送回这里），通常是 https。
- GitHub Enterprise Server 填上它的地址即可。
- 这个流程和发起它的浏览器绑定：链接被别人拿到也用不了。
- 如果在 GitHub 上没有完成安装，平台凭据页会显示"去安装"按钮；之后在 GitHub 上自己安装的，点"验证"会自动找到安装。

**手动创建**：

1. 在组织的 Settings → Developer settings → GitHub Apps 新建一个 App。
   - Webhook 不需要，可以关闭。
   - 仓库权限：Contents 读写、Metadata 只读。自动建仓还需要 Administration 读写。推送 `.github/workflows/` 下的文件需要 Workflows 读写。
2. 生成并下载私钥（`.pem`），记下 App ID。
3. 把 App 安装到组织上，选择 **All repositories**，之后新建的镜像才在它的范围内。
4. 添加 target：`gr target add github --provider github --namespace acme --app-id 123456 --private-key-file key.pem`。
   - 安装 ID 会按 `--namespace` 自动查找，也可以用 `--installation-id` 指定。
   - 保存时会实际换一次令牌，App ID、私钥或安装不对会当场报错。

限制：安装令牌不能在个人账号下建仓，所以 App 只能在组织下自动建仓；个人账号下的镜像仓库需要事先建好，并在 App 的安装范围内。

### 3. 声明备份规则（binding）

```bash
gr bind '*' github                    # 所有组织的新仓库都备份到 github
gr bind '*' gitlab
gr bind acme backup                   # 只有 acme 组织的仓库额外备份到 backup
gr bind '*' github --name-template '{org}-{name}'   # 多个组织共用一个命名空间时避免重名
```

一个镜像位置（平台 + 命名空间 + 仓库名）只能属于一个 Hub 仓库。如果规则算出的位置已被占用，就跳过这条规则，push 输出里会说明原因。

### 4. 拿到地址，push

```bash
gr token create laptop --scopes create     # 打印一次 token，作为 git 的 HTTPS 密码使用

git remote add hub https://git.example.com/acme/demo.git
git push hub main
```

```
remote: gitrepo: syncing to 3 mirror(s)…
remote: gitrepo:   [ok]       github:acme/demo        1 ref(s) updated
remote: gitrepo:   [ok]       gitlab:acme-group/demo  1 ref(s) updated
remote: gitrepo:   [ok]       backup:mirrors/demo     1 ref(s) updated
To https://git.example.com/acme/demo.git
 * [new branch]      main -> main
```

不想等就用 `git push -o gitrepo.wait=0`，同步会在后台继续。

### 5. 查看状态

```bash
gr status                 # 全部仓库
gr status acme/demo       # 单个仓库：每个镜像的状态、错误和分叉详情
gr runs acme/demo         # 同步历史
```

## 分叉怎么处理

有人绕过 Gitrepo 直接 push 到镜像（比如在 GitHub 上合并了 PR），Gitrepo 就不会覆盖那个分支：

```
remote: gitrepo:   [ok]       github:acme/demo  1 ref(s) updated
remote: gitrepo:   [diverged] gitlab:acme-group/demo  refs/heads/main
```

两种解决方式：

1. **把镜像上的提交合并回来**（推荐）：`git pull <镜像地址> main`，然后 push 到 Gitrepo。新提交是镜像内容的后代，同步时可以快进，分叉自动消除。
2. **以 Hub 为准覆盖**：`gr sync acme/demo --overwrite`。被覆盖的镜像内容先保存到 Hub 的 `refs/backup/<时间>/remotes/<id>/refs/heads/main`。

希望某个镜像永远以 Hub 为准，可以设置 `gr remote set acme/demo gitlab --on-divergence overwrite`（同样会先备份）。

同步规则逐个 ref 判断：

| 镜像上的值 | 动作 |
| --- | --- |
| 与 Hub 一致 | 无需操作 |
| 不存在 | 创建（lease 要求"不存在"） |
| 等于 Gitrepo 上次推送的值 | 更新或删除（必要时强推） |
| 是 Hub 值的祖先 | 快进（不丢任何东西；只对分支生效，别人打的标签永远不会被移动） |
| 其他情况 | 分叉：告警，或先备份再覆盖 |

每个推送操作都把刚观测到的远端值作为 lease。如果观测和推送之间远端又被改动，远端会拒绝这次推送，下一轮同步把它识别为分叉。

## 备份与清除

被覆盖的历史不会立刻消失。这包括 Hub 上的强推和删分支、带 `--force` 的导入、以及 `--overwrite` 覆盖掉的镜像提交，它们会以隐藏 ref 的形式在 Hub 上保留 `sync.backup_retention`（默认 30 天）。镜像上被覆盖的提交连同它引用的 LFS 文件一起取回保存。如果某个备份引用的 LFS 文件不在 Hub 上，恢复会被拒绝（409），因为恢复出来的分支永远无法同步到镜像。

```bash
gr backup list acme/demo                                       # 时间、来源、原分支、提交、到期
gr backup restore acme/demo refs/backup/<时间>/refs/heads/main  # 恢复成新分支 restore/main-<时间>，也会同步到镜像（标签的备份恢复成它指向的提交）
gr backup purge acme/demo --all --lfs --yes                     # 彻底清除
```

**谁能拿到备份**：备份不会出现在 clone、fetch 和 `ls-remote` 里，知道提交 ID 也取不回来，HTTPS 和 SSH、协议 v0 和 v2 都一样，有写权限的人也不例外；要拿回备份，用上面的 `gr backup restore`。
- Hub 在打包前检查客户端要的每个对象：提交和标签必须能从可见的分支或标签到达；只被备份（或 `refs/gitrepo/` 下的内部 ref）引用的文件和目录对象也不发送。被拒绝时，客户端会看到 `gitrepo: refusing to send <ID>: …`。
- 协议 v2 的功能照常可用：partial clone（`--filter=blob:none`）、bundle-uri、按 ID 拉取分支上的提交。
- 例外：已经没有任何 ref 引用、还没被 gc 删掉的对象里，文件和目录对象知道完整 ID 仍能取回（提交不能）。
- 备份仍在 Hub 的磁盘上，实例快照也包含它们，所以泄露的密钥仍然要清除、要轮换，见下文。

**推送了密钥怎么办**：先强推去掉它（分支受保护时，先用 `gr protect rm` 临时取消保护），再执行 `gr backup purge … --lfs`。清除会删除备份，并把只被备份引用的提交和 LFS 文件从 Hub 上彻底删掉（`git gc`），此后按 SHA 也取不回来。几点注意：
- 清除期间这个仓库的 push 会被拒绝，提示稍后重试：push 可能让一个正要被删除的旧对象重新被引用。清除会先等正在进行的 push 结束，大仓库的 gc 可能需要几分钟；
- 最近 5 分钟内写入的内容会被保留，例如为下一次 push 刚上传的 LFS 文件；
- 镜像平台上的副本要在各平台上自行处理；
- 公开仓库的源码包和 bundle 如果经过 CDN 缓存，CDN 上可能还留着旧副本，需要在 CDN 上自行清除；
- 无论如何都要轮换泄露的密钥。

控制台仓库页的"备份"标签页也可以恢复和清除。

## 分支保护

```bash
gr protect add '*' main                    # 所有仓库的 main：禁止强推和删除
gr protect add 'acme/*' 'release/*'        # acme 下所有仓库的 release/ 分支
gr protect add acme/app 'refs/tags/v*'     # 版本标签不能被移动或删除
gr protect add acme/app develop --allow-delete   # 只禁止强推
gr protect add 'acme/*' main --allow-force --allow-delete --pushers 'ci,user:alice'   # 只有 ci 和 alice 能推送 main
gr protect list
gr protect rm 3
```

受保护的分支在 Hub 上不能被强推（改写历史）或删除，HTTPS 和 SSH 都一样。镜像只接收 Hub 上有的内容，所以镜像上的历史也不会被改写。受保护的标签不能被移动或删除。一次 push 里只要有一个 ref 被拒绝，整个 push 都不生效。

- 仓库写法与 token 的仓库范围相同（`acme/app`、`acme/*`、`*`；只写组织名 `acme` 会被拒绝，因为它匹配不到任何仓库）；分支可以写名字或模式，标签要写完整的 `refs/tags/…`。和 shell 通配一样，`*` 不跨越 `/`。
- 只禁止强推、允许删除的规则（`--allow-delete`）不能被"先删除、再用改写过的历史重建"绕过：重建时如果不包含删除前的提交（删除时备份在 `refs/backup/` 下，保留期内都会检查），同样按强推拒绝。受保护的标签删除后，只能在原来的提交上重建。
- 没有例外：admin 也一样。确实需要改写时（例如清除误提交的密钥），先删除规则，改写完再加回来。规则的增删都记在审计日志里，被覆盖的历史照常保存在 `refs/backup/` 下。
- `--pushers` 限定只有哪些身份能推送匹配的分支（其他人即使有写权限也会被拒绝），写令牌名（`ci`）、账户（`user:alice`）、SSH 密钥（`ssh:laptop`）或单点登录（`sso:*`），逗号分隔，可以用 `*`。
- 控制台的"分支保护"页面可以管理规则，仓库页面会显示适用于它的规则。
- 规则读取失败时（例如数据库异常），push 会被拒绝，而不是绕过规则。

## 推送规则

在 Hub 上定一次规则，所有 push 都按它检查，镜像只会收到合规的提交。GitLab 的 push rules、GitHub 私有仓库的 rulesets 这类功能在这些平台上要付费；在 Gitrepo 上，规则由 Hub 执行，镜像平台用免费版即可。

```bash
# Conventional Commits 提交说明，分支命名
gr rules add conventional --repos 'acme/*' \
  --message-regex '^(feat|fix|docs|style|refactor|perf|test|build|ci|chore|revert)(\(.+\))?!?: .+' \
  --branch-regex '^(main|develop|(feature|fix|release)/.+)$'
# 所有仓库：禁止提交密钥、二进制和大文件
gr rules add hygiene --prevent-secrets --deny-files '\.(exe|dll|zip)$' --max-file-size 20MiB
# 只接受公司邮箱，提交要有 Signed-off-by（DCO）
gr rules add company --author-email-regex '@example\.com$' --require-signoff
gr rules list
gr rules set conventional --disable        # 先停用，保留规则
gr rules rm company
```

可以检查的内容：

| 规则 | 说明 |
|---|---|
| `--message-regex` | 每个新提交的说明都要匹配（合并提交不检查） |
| `--message-deny-regex` | 提交说明不能匹配，例如 `'(?i)\bwip\b'` |
| `--require-signoff` | 提交说明要有 `Signed-off-by:`（`git commit -s`） |
| `--branch-regex`、`--tag-regex` | 新建的分支、标签名要匹配（已有的不受影响） |
| `--author-email-regex` | 作者和提交者的邮箱都要匹配 |
| `--deny-files` | 新增或修改的文件路径不能匹配 |
| `--prevent-secrets` | 不能提交私钥文件（`id_rsa` 等）、凭据文件（`.netrc`、`.git-credentials`、`.aws/credentials`、`.p12`、`.key` 等）、`.env`（`.env.example` 这类模板除外），以及内容里含私钥或常见平台令牌（GitHub、GitLab、AWS、Slack、Gitrepo 等）的文件 |
| `--max-file-size` | 单个文件的上限（另外还有按镜像平台计算的上限，见"策略"） |

- **只检查新提交**：只检查 Hub 上的分支和标签里还没有的提交和文件。规则生效前已经在 Hub 上的历史不受影响，所以随时可以加规则，不需要先清理历史。
- **整个 push 一起拒绝**：有一个提交不符合，整个 push 都不生效，所有原因一次列出（包括分支保护的原因）。被拒绝的 push 记在审计日志里（`git push rejected`），能看到是谁、推了什么、为什么被拒。
- **多条规则同时生效**：适用于一个仓库的规则都会检查；`--repos` 的写法与 token 的仓库范围相同，可以写多个。
- 正则使用 Go（RE2）语法。
- 控制台的"推送规则"页面可以管理规则，有常用模板；仓库页面会显示适用于它的规则。
- 规则读取失败时，push 会被拒绝，而不是绕过规则。

### 在本地提前检查

```bash
cd my-project
gr hooks install                 # 远端默认是 hub，没有就用 origin；--remote 指定
gr rules check                   # 手动检查当前分支还没推送的提交
```

`gr hooks install` 在这个仓库里装上 `commit-msg` 和 `pre-push` 两个钩子，用和 Hub 完全相同的规则检查：提交说明不符合时 `git commit` 当场失败，提交内容不符合时 `git push` 在发送前就失败，不用等 Hub 拒绝。

- 规则从 Hub 读取（`GET /api/repos/{org}/{name}/push-rules`，对仓库有读权限即可），用的是这个远端已有的 git 凭据（地址里的令牌或 credential helper），也可以用 `GITREPO_TOKEN`。读到的规则缓存 10 分钟；Hub 暂时连不上时，用上次缓存的规则，没有缓存就跳过本地检查。
- 只检查推到 Hub 的 push，推到其他远端不检查。
- `git commit --no-verify`、`git push --no-verify` 只能跳过本地检查，Hub 照样检查。
- 已有的同名钩子不会被覆盖，除非加 `--force`。删除 `.git/hooks/commit-msg` 和 `pre-push` 即可卸载。

### 镜像上的直接提交

规则在 Hub 上执行。有人绕过 Hub 直接推到镜像时，Gitrepo 会把它当作分叉报告；镜像设为 `--on-divergence overwrite` 时，下一次同步会把镜像恢复成 Hub 的内容（被覆盖的提交备份在 Hub 的 `refs/backup/` 下）。如果需要从根本上避免，可以只把镜像的写权限给 Gitrepo 使用的凭据。

## 接管已有仓库

如果镜像仓库里已经有 Gitrepo 没写过的内容（比如以前直接在 GitHub 上维护的项目），Gitrepo 不会自动往里写，首次同步会失败并提示：

```
remote: gitrepo:   [failed]   github:acme/app  adoption required: the mirror repository already contains 3 ref(s) Gitrepo did not write …
```

确认它就是这个 Hub 仓库对应的镜像后再接管：`gr remote adopt acme/app github`（或在 `gr remote add` 时加 `--adopt`）。接管后，已有的分支只会快进或被报告为分叉，不会被覆盖。这样可以防止某条备份规则把一个新的 Hub 仓库指向别人已有的项目。

修改镜像的地址（`url`），或者修改 target 的命名空间、URL 模板、服务器地址之后，镜像指向的已经是另一个仓库。Gitrepo 会忘掉关于旧仓库的一切记录（推送过的 ref、分叉、已同步的 Release、接管状态），把新位置当作新加的镜像：新位置已有内容时同样需要先接管。

## 一个仓库拆成多个镜像（monorepo）

Hub 上的一个仓库可以按目录或按分支，拆成几个对外的仓库。每个镜像可以有一个"视图"，决定它从 Hub 同步哪些内容；没有视图的镜像同步全部内容。

```bash
# 按目录拆：services/api 目录的历史成为 acme/api 仓库（目录内容在新仓库的根目录），api-v1.0 标签推成 v1.0
gr remote add acme/mono github --name api --subdir services/api --tag 'api-v*:v*'

# 按分支拆：Hub 的 web 分支推成 acme/web 仓库的 main
gr remote add acme/mono github --name web --branch web:main

# 修改或去掉视图（下一次同步按新视图改写镜像）
gr remote set acme/mono github:acme/api --branch main --tag 'api-v*:v*' --subdir services/api
gr remote set acme/mono github:acme/web --all
```

- **按目录拆**：
  - 镜像只包含改动过这个目录的提交，作者、时间、说明都保留，但提交是重新生成的，SHA 和 Hub 上不同。生成方式和 `git subtree split` 完全相同，同样的历史得到同样的提交，用 git subtree 手工拆分的结果也一样。
  - 第一次同步要遍历整个历史；之后只处理新的提交。
  - 不改动这个目录的 push，不会在这个镜像上产生新提交。
  - 目录被删除时，镜像保持删除前的状态。
- **按分支拆**：只推送列出的分支（可以改名，可以用 `*`），提交原样不变。不写 `--branch` 时同步全部分支。
- **标签和 Release**：
  - 标签用 `--tag` 选择并改名，例如 `api-v*:v*`。
  - 不写 `--tag` 时，完整镜像同步全部标签；按目录拆或用 `--branch` 只选部分分支的镜像不同步标签，因为 monorepo 的标签通常只属于其中一部分。
  - 按目录拆时，附注标签会改写为指向拆出的提交（原签名无法保留）。
  - Release 跟着标签走：Hub 上发布 `api-v1.0`，只在得到这个标签的镜像上创建，名字是映射后的 `v1.0`。
- **单向同步**：和所有镜像一样，内容只从 Hub 流向镜像。在拆出的仓库上直接提交，会被报告为分叉；按目录拆的镜像也无法把修改合并回 Hub。
- **修改视图**：下一次同步会按新视图改写镜像。不再包含的分支和标签会被删除，变化的会被强制更新，原来的值备份在 Hub 的 `refs/backup/` 下。
- 只包含部分内容的镜像不能用来导入或恢复 Hub。清除备份时，拆分结果会一并删除，下次同步时重新生成（结果不变）。
- 控制台仓库页的镜像列表显示每个镜像的视图，"视图"按钮可以修改；添加镜像时也可以设置。

## 导入已有项目 / 从镜像恢复

已经在 GitHub、GitLab 等平台上的项目，一条命令就能让 Gitrepo 成为它的 Hub：

```bash
gr repo import acme/demo --from github        # 平台上的 acme/demo（命名空间、仓库名都可以另外指定）
```

Gitrepo 会拉取所有分支、标签以及 LFS 对象，作为 Hub 的内容（HEAD 跟随平台上的默认分支），并把这个来源记为已接管、已同步，然后同步到其他镜像。之后大家改为 push 到 Gitrepo 即可。

Hub 的数据丢失时，也用同一条命令从任意一个镜像恢复。如果 Hub 上已经有内容，必须加 `--force`；被替换的 ref 会先备份到 `refs/backup/`。Web 控制台的仓库页也提供这个功能。

## Git LFS

客户端照常使用：`git lfs track`、`git push`。Hub 本身就是 LFS 服务器（`<仓库地址>/info/lfs`），使用相同的令牌和权限。读权限可以下载，写权限可以上传，公开仓库允许匿名下载。

同步时，Gitrepo 先把本次新引用的 LFS 对象用 `git lfs push` 上传到各镜像，再推送 ref。只上传本次同步新增的对象，不会每次重传整个历史。如果某个指针对应的对象不在 Hub 上，引用它的 ref 会被暂缓并报告原因，而不是把缺内容的指针推出去；其余 ref 照常同步。

仓库里提交的 `.lfsconfig` 不会影响 Gitrepo 向镜像同步时使用的 LFS 地址：git-lfs 在一个看不到仓库内容的临时仓库里运行。镜像凭据也只会发给该镜像自己的地址。

- 镜像平台要开启 LFS：GitHub 默认开启，但有存储配额；GitLab 默认开启；Gitea/Forgejo 需要服务端启用 LFS。通过 SSH 访问的通用镜像，需要服务端支持 `git-lfs-authenticate`。
- 上传到 Hub 时，按该仓库所有镜像中最严的 LFS 大小上限拒绝过大的对象。GitHub 默认 2 GB（Team 和 Enterprise 套餐更高，可用 `gr target update github --max-lfs-object-size <字节>` 覆盖）；全局上限用 `policy.max_lfs_object_size` 设置。
- LFS 传输链接 15 分钟有效（git-lfs 会自动重新获取），所以撤销令牌后最多 15 分钟就会失效。
- 对象存放在 Hub 仓库目录下的 `lfs/objects/`，`gitrepo backup` 会一并备份（见[实例备份与恢复](#实例备份与恢复)）。
- 暂不支持 LFS 文件锁：`git lfs lock` 会返回明确的错误；推送时的锁检查会通过，不会产生警告。

## SSH

设置 `ssh.listen`（或环境变量 `GITREPO_SSH_LISTEN=:2222`）即可启用 SSH，之后用公钥代替令牌：

```bash
gr key add laptop --scopes create --file ~/.ssh/id_ed25519.pub
gr ssh                                  # 查看地址和主机指纹，用于核对 known_hosts
git remote add hub ssh://git@git.example.com:2222/acme/demo.git
git push hub main
```

- 公钥和令牌一样带权限（read/write/create）和仓库范围。push 自动建仓、pre/post-receive、镜像同步与 HTTPS 完全一致。
- 支持 Git 协议 v2，也支持通过 SSH 使用 git-lfs（走 `git-lfs-authenticate`，实际传输经由 HTTPS，所以 `public_url` 要配置成客户端能访问的地址）。
- 主机密钥在首次启动时生成，保存在 `<data_dir>/ssh/host_ed25519_key`，`gitrepo backup` 会一并备份，恢复后客户端不会看到主机密钥变化的警告。
- 不提供 shell：`ssh git@…` 只会回一句问候并断开。
- 只接受 ed25519、ECDSA，以及至少 2048 位的 RSA 公钥。

## 源码包

构建只需要代码、不需要历史时，可以直接下载源码包：

```bash
curl -fL -u x:$TOKEN https://git.example.com/archive/acme/demo/<sha>.tar.gz -o src.tar.gz
curl -fL -u x:$TOKEN https://git.example.com/archive/acme/demo/release/1.2.zip -o src.zip   # 分支或标签名也可以
```

- 鉴权与 clone 相同：公开仓库允许匿名下载，私有仓库需要 read 权限。
- 只提供分支和标签能到达的提交（`refs/backup/` 里的内容不会被下载）。
- 按完整 SHA 下载时内容不可变：公开仓库返回 `Cache-Control: public, immutable`，可以放在 CDN 上永久缓存；按分支或标签名下载不缓存。
- LFS 文件在源码包里是指针文件。

## Release

Release（说明和附件）在 Gitrepo 上发布一次，就会同步到这个仓库所有支持 Release 的镜像：GitHub、GitLab、Gitea/Forgejo、Gitee。

```bash
git push hub v1.2.0
gr release create acme/demo v1.2.0 --title "1.2.0" --notes-file CHANGELOG.md dist/*.tar.gz dist/SHA256SUMS
#   github:acme/demo        synced
#   gitlab:acme-group/demo  synced
#   gitee:acme/demo         waiting   ← 标签还没同步到这个镜像，同步完成后自动发布
```

- **先有标签，再有 Release**：标签同步到某个镜像（并且和 Hub 上的完全一致）之后，Release 才会在那里创建，平台不会自己从某个分支建出一个标签。在此之前状态为 `waiting`，每次同步结束后会自动重试。
- **改动会跟上**：改说明（`gr release edit`）、追加或替换附件（`gr release upload`）、删除附件（`gr release remove-file`）都会同步到各镜像。没有变化的附件不会重复上传；平台改了文件名（GitHub 会把空格等字符换掉）也认得出来。
- **删除**：`gr release rm` 删除各镜像上由 Gitrepo 创建的 Release，标签保留。镜像上的 Release 如果已被别人删掉重建，就不会再去动它。有镜像删除失败时，Hub 上的 Release 保留、改为未发布（不会在已经删掉的镜像上重新出现），重试即可。
- **不覆盖别人的 Release**：镜像上已有同名 Release、但不是 Gitrepo 创建的，显示为 `conflict`，原样保留。确认后可以用 admin token 执行 `gr release publish … --adopt` 接管：此时会更新它的标题和说明，并补上 Gitrepo 的附件，它原有的附件保留。删除被接管的 Release 时，只删除 Gitrepo 上传的附件，Release 本身留在平台上。
- **草稿**：`--draft` 只保存在 Hub 上，之后用 `gr release publish` 发布。草稿、以及各镜像的状态和错误信息，只有对仓库有 write 权限的人能看到。
- **CI 不需要 admin token**：Release 相关接口的权限按仓库计算，对仓库有 `write` 权限的 token 就能发布，例如 `gr token create ci --scopes write --repos 'acme/*'`。读取 Release 和下载附件与 clone 的权限相同。
- **附件**：附件也保存在 Hub 上（`gr release download`），单个文件默认最大 2 GiB（`releases.max_asset_size`），会随 `gitrepo backup` 一起备份。
- **各平台的差异**：GitLab 没有"预发布"标记；GitLab 的附件以项目上传文件加 Release 链接的形式出现，删除附件只删除链接。Gitee 要求 Release 有说明，没有填写时使用标题。纯 Git 服务器（generic）没有 Release，显示为 `unsupported`。
- 失败的镜像在后台按 30s、1m、2m… 退避重试，上限 1 小时；手动发布（`gr release publish`）会立即重试。已经同步到所有镜像的 Release 不会产生任何 API 调用。控制台的仓库页可以创建、发布和删除 Release。

## 首次克隆加速（bundle-uri）

大仓库的首次克隆（比如 CI 冷启动）可以先下载一个预先打好的 bundle 文件，再只拉取之后的增量：

```yaml
bundles:
  enabled: true
  min_size: 50MiB   # 小于这个大小的仓库不打 bundle
  interval: 24h     # bundle 最快多久重建一次（只在 ref 有变化时重建）
```

客户端需要开启：`git config --global transfer.bundleURI true`，然后照常 `git clone`（协议 v2，HTTPS 和 SSH 均可）。

- bundle 只包含分支和标签，不含 `refs/backup/`。仓库被注销时，它的 bundle 也会一并删除。
- 公开仓库的 bundle 链接不变、可以永久缓存，适合放在 CDN 后面。私有仓库的 bundle 链接里带有 15 分钟有效的签名令牌，git 下载时不需要额外的凭据。

## 通知

```bash
# 下游 CI：同步完成后按 SHA 触发构建，带 HMAC 签名
gr webhook add ci --url https://ci.example.com/hooks/gitrepo --events sync.completed --secret-env HOOK_SECRET

# 值班群：只推告警（URL 里带有机器人的 key，用环境变量传入，入库加密）
gr webhook add oncall --format wecom --url-env WECOM_BOT_URL --events 'remote.*,credential.expiring'

gr webhook test 2
```

| 事件 | 何时触发 |
| --- | --- |
| `push` | Hub 收到 push（各 ref 的新 SHA、推送者） |
| `sync.completed` | 一轮同步至少改动了一个镜像（变更的 ref、SHA 和每个镜像的结果）；没有变化的巡检不触发 |
| `remote.diverged` | 镜像进入分叉状态（只在状态变化时触发一次） |
| `remote.failed` | 镜像连续失败达到 `alerts.failure_threshold` 次（默认 3） |
| `remote.recovered` | 告警过的镜像恢复同步 |
| `credential.expiring` | target 凭据在 `alerts.credential_expiry_warning`（默认 14 天）内过期，每天最多一次；GitHub、GitLab 令牌的过期时间自动读取，其它的用 `gr target update NAME --expires 2027-01-31` 设置 |

`--format` 支持 `json`（默认，完整载荷）、`slack`、`wecom`、`feishu`、`dingtalk`。

JSON 投递带以下请求头：`X-Gitrepo-Event`、`X-Gitrepo-Delivery`；配置了 secret 时还带 `X-Gitrepo-Signature-256: sha256=<HMAC-SHA256(secret, body)>`，校验方式与 GitHub webhook 相同。失败的投递会在 5s、30s、2m 后重试。`--repos 'acme/*'` 可以只接收部分仓库的事件；这样的 webhook 收不到不属于某个仓库的事件（`credential.expiring`），以免一个团队的 webhook 得知整个实例的凭据情况。飞书和钉钉机器人的"签名校验"安全设置暂不支持，请改用关键词（例如 `Gitrepo`）或 IP 白名单。

## 部署钩子（StackEnigma 等）

分支有新提交时，通知部署平台去部署。每个钩子盯一个仓库的一个分支，触发时机二选一：

- **push 到 Hub 后**：平台直接从 Hub 构建时用。
- **同步到某个镜像后**：平台从镜像构建时用，例如 StackEnigma 从 GitHub 拉代码。要等 GitHub 上已经有了这个提交才通知，否则平台会构建到旧版本。

```bash
# 在 StackEnigma 服务的"部署钩子"里新建一个，把地址和签名密钥（standardSecret，whsec_ 开头）交给 Gitrepo
export SE_DEPLOY_URL=… SE_DEPLOY_SECRET=whsec_…
gr deploy add acme/app production --stackenigma --url-env SE_DEPLOY_URL --secret-env SE_DEPLOY_SECRET --after github:acme/app

# 任意平台：从 Hub 构建 develop 分支，带 Bearer 令牌
gr deploy add acme/app staging --url https://deploy.example.com/hooks/app --token-env DEPLOY_TOKEN --branch develop

gr deploy trigger acme/app production    # 立即部署当前提交
gr deploy list acme/app                  # 最近一次投递的提交、状态和时间
```

- **请求格式**：每次投递是一个 JSON POST：
  ```json
  {"type":"deploy.requested","timestamp":"…","data":{"hook":"production","repository":"acme/app","branch":"main","ref":"refs/heads/main",
   "commit":"<sha>","source":"github:acme/app","source_url":"https://github.com/acme/app.git","clone_url":"https://git.example.com/acme/app.git",
   "trigger":"sync","pusher":"…"}}
  ```
- **签名**：
  - 按 [Standard Webhooks](https://www.standardwebhooks.com/) 签名，请求头为 `webhook-id`、`webhook-timestamp`，配置了密钥时还有 `webhook-signature`。
  - 同时带 `X-Gitrepo-Signature-256`，和[通知](#通知)的签名一样。
  - 配置了令牌时，带 `Authorization: Bearer <令牌>`。
- **重试与合并**：失败的投递在 5s、30s、2m 后重试。一个钩子在投递时，后来的提交只保留最新的一个，因为部署只需要最新版本。
- **控制台**：仓库页的"部署"标签可以添加、编辑、立即部署，并查看最近一次投递的结果。
- 地址、令牌和密钥都加密保存。删除镜像时，等待它的部署钩子一并删除。

## 免凭据拉取地址

有的部署平台只能填一个 git 地址，不支持令牌、用户名密码或 SSH 密钥。私有仓库可以给它一个免凭据拉取地址：

```bash
gr pull-url create acme/web --branch main --note 'StackEnigma 生产环境'
#   https://git.example.com/-/pull/mw3pbhpdea33oejuag33h4uik5e64rug/acme/web.git   （只显示这一次）
```

1. 把这个地址填到部署平台，部署一次。
2. 这时地址还没有授权，平台拿到的只是一个说明文件 `GITREPO-AUTHORIZE.md`，里面和提交说明里都有确认码（形如 `6QX2-94DX`）。确认码同时记在服务日志里，控制台上也能看到。
3. 在控制台仓库页的"部署"标签里，这个地址显示为"等待授权"，并列出拉取过它的来源（IP 和客户端）。确认是你的平台后点"授权"：输入确认码，确认仓库和分支；用账号密码登录的，还要再输入一次密码。命令行用 `gr pull-url approve 1 --code 6QX2-94DX`。
4. 再部署一次，平台就拿到了仓库内容。

```bash
gr pull-url list acme/web
gr pull-url set 1 --branch main --branch release   # 改提供的分支
gr pull-url set 1 --tags                           # 同时提供标签
gr pull-url set 1 --allow-ip 203.0.113.0/24        # 只允许这个网段
gr pull-url set 1 --disable                        # 暂停，之后 --enable 恢复
gr pull-url rm 1                                   # 删除，地址立即失效
```

- **地址就是密钥**：地址里的随机部分（160 位）就是凭据，Gitrepo 只保存它的哈希。请像令牌一样保管；泄露了就删除，再建一个新的。授权这一步确认的是"平台确实拉到了这个地址、来源是你认识的"，不能代替地址本身的保密。
- **只读，只给选中的分支**：不能 push。没选的分支和标签不会出现在引用列表里，也不能按提交 ID 拉取：拉取地址固定使用 git 协议 v0，因为在 v2 里客户端可以按 ID 拉取任何对象，包括隐藏分支上的提交。默认分支不在所选分支里时，平台要指定分支名。
- **Git LFS**：可以下载 LFS 文件，不能上传。
- **来源限制**：可以限定只允许一个 IP 或网段。部署平台的出口 IP 常会变化，所以默认不限。Gitrepo 在反向代理或平台网关后面时，要先设置 `trusted_proxies`（或 `GITREPO_TRUSTED_PROXIES`），否则看到的来源都是网关的地址。
- **确认码**：24 小时内有效，过期后再拉取一次会生成新的。授权前最多记录 10 个不同的来源；出现不认识的来源时，说明地址可能已经泄露，请删除它。
- **审计**：创建、授权（含授权前拉取过的来源）、修改和删除都记在审计日志里。
- 只在 Hub 上提供，边缘节点上没有拉取地址。
- 平台支持令牌（地址里带 `x:<令牌>@`）或 SSH 密钥时，用那两种方式更方便，权限也可以按令牌管理。拉取地址是给不支持它们的平台的备选。

## 策略

在 Hub 的 pre-receive 阶段执行：

- 只允许推送 `refs/heads/*` 和 `refs/tags/*`（像 `refs/pull/*` 这样的 ref 推到别的平台会被拒绝）；
- 单个文件不能超过所有镜像中最严的上限：GitHub 为 100 MiB，可以用 `--max-file-size` 按 target 覆盖，也可以用 `policy.max_file_size` 设全局上限；
- 推送的 LFS 指针必须有对应的对象已上传到 Hub，否则拒绝，避免镜像上出现"有指针、没内容"的文件。

## 访问控制

| scope | 能做什么 |
| --- | --- |
| `read` | clone / fetch |
| `write` | 另外可以 push 已有仓库 |
| `create` | 另外可以通过 push 新地址来建仓 |
| `admin` | 另外可以使用管理 API 和 `gr` |
| `edge` | 给[边缘节点](#只读边缘节点)用：读取所有仓库和复制状态，不能写 |

例外：Release 接口按仓库授权，`write` 权限就能发布 Release，见 [Release](#release)。

`gr token create ci --scopes read --repos 'acme/*'` 可以把 token 限制在部分仓库。token 只存 SHA-256 哈希。`--public` 仓库允许匿名读。

**轮换 token**：生成新值，名称、权限和仓库范围不变，新值只显示一次。

```bash
gr token rotate ci --grace 24h    # 例行轮换：旧值再用 24 小时，CI、部署平台有时间换上新值
gr token list                     # 看旧值还有没有人在用（"PREVIOUS VALUE" 一列）
gr token end-grace ci             # 都换好了：提前作废旧值
gr token rotate laptop            # 泄露了：不给宽限，旧值立即失效
```

- `--grace` 最长 30 天。再次轮换时，上一次留下的旧值立即失效。
- 边缘节点同步宽限期，旧值在边缘节点上同样按时失效。
- 每次轮换都记入审计日志，日志里不含令牌值。
- 控制台"访问令牌"页面的"轮换"按钮做同样的事。
- 部署时设置的管理令牌（`GITREPO_ADMIN_TOKEN`）不存在 Gitrepo 里：改环境变量后重启即可轮换。

修改可见性：`gr repo set acme/demo --visibility private`（控制台仓库页也可以改）。
- Hub 先改，限制立即生效；
- 然后通过平台 API 修改各镜像，逐个报告结果。凭据上固定了可见性（`--visibility`）的镜像保持不变，没有 API 的镜像需要到平台上手动修改。
- 从公开改为私有时注意：如果源码包曾经通过 CDN 缓存，缓存里可能还有，需要另行清除。

名为 `admin` 的 token 不能创建：这个名字留给启动时配置的管理员 token，审计日志里才不会混淆。

注意：备份（`refs/backup/*`）不会出现在 clone、ls-remote、源码包和 bundle 里，知道 SHA 也不能通过 git 取回，但它们引用的对象仍在 Hub 仓库中。敏感内容请用 `gr backup purge` 彻底清除，见[备份与清除](#备份与清除)。

## 账户（用户名和密码）

控制台用用户名和密码登录，不必每次输入管理令牌。

- **第一个账号**：
  - 第一次打开控制台时，登录页会要求输入管理令牌（`GITREPO_ADMIN_TOKEN`），然后创建第一个账号。
  - 它是管理员，以后用它登录。
  - 只要还没有任何账号，就可以这样创建；有了账号以后，这个入口就关闭了。
- **忘记密码**：在登录页点"忘记密码"，用管理令牌给账号设置新密码，这个账号已经登录的地方都会退出。管理员也可以在"账户"页面，或用 `gr user passwd NAME`，给别人设置密码。
- **其他账号**：
  - 在"账户"页面或用 `gr user add` 添加。
  - 可以是管理员，也可以只有 `read`、`write`、`create` 权限并限定仓库范围，和访问令牌一样。
  - 没有管理权限的账号登录控制台后，只能修改自己的密码，主要用于 git。
- **当作 git 凭据**：
  - HTTPS 的用户名填账号名，密码填登录密码：`git clone https://alice@git.example.com/acme/app.git`。
  - 但密码能做这个账号的所有事情，不能按机器限制，泄露后也只能整体改密码。CI、服务器、部署平台请用[访问令牌](#访问控制)或 SSH 密钥。
  - 边缘节点只认令牌和 SSH 密钥，不认账号密码。
- **安全**：
  - 密码用 bcrypt 保存，至少 8 个字符。
  - 同一个账号连续输错 5 次，或同一个地址输错 20 次，会被暂时锁定：从 1 分钟开始，每次翻倍，最长 15 分钟。用户名不存在时，耗时也和密码错误一样，不会暴露哪些账号存在。
  - 修改密码、修改权限、停用或删除账号，都会让这个账号已经登录的地方退出。
  - 最后一个启用的管理员账号不能删除、停用或降级。
- **审计**：登录（包括失败的）、创建、重置、修改都记入审计日志，操作者为 `user:<账号名>`，用密码做的 push 也一样。
- **管理令牌**：管理令牌仍然可以登录（登录页的"使用访问令牌登录"），`gr` 也继续用它或其他 admin 令牌。

```bash
gr user add alice --admin --password-env ALICE_PW
printf '%s\n' "$PW" | gr user add reader --scopes read --repos 'acme/*' --password-stdin
gr user list
gr user passwd alice --password-env NEW_PW
gr user set reader --disable
```

## 登录方式（StackEnigma / OIDC）

除了管理令牌，控制台还可以用 StackEnigma 或任何 OpenID Connect / OAuth 2.0 账号登录。添加后，登录页会出现"使用 StackEnigma 登录"这样的按钮。

```bash
# 1. 在身份提供方那里把 Gitrepo 注册为 OAuth 应用（Web 应用），回调地址是
#    <public_url>/auth/oidc/<名称>/callback，gr sso add 也会打印出来
# 2. 添加
export SE_CLIENT_SECRET=…
gr sso add stackenigma --stackenigma --issuer https://<StackEnigma 身份服务> --client-id gitrepo \
    --client-secret-env SE_CLIENT_SECRET --allow '*@example.com'
gr sso check stackenigma        # 读取 Issuer 的发现文档，显示端点和回调地址

# 其他 OpenID Connect 提供方：Keycloak、Authentik、Azure AD、Google、GitLab……
gr sso add keycloak --issuer https://sso.example.com/realms/dev --client-id gitrepo \
    --client-secret-env KC_SECRET --allow group:gitrepo-admins

# 只有 OAuth 2.0、没有 OpenID Connect 的（Gitea、GitHub 等）：手动填写端点
gr sso add forge --auth-url https://git.example.com/login/oauth/authorize \
    --token-url https://git.example.com/login/oauth/access_token \
    --userinfo-url https://git.example.com/api/v1/user --client-id … --client-secret-env FORGE_SECRET --allow sub:1
```

- **谁能登录**：用这种方式登录的人是这个 Gitrepo 的管理员，所以必须用 `--allow` 写明放行谁：
  - 邮箱，或通配如 `*@example.com`。只匹配提供方标记为已验证的邮箱；提供方不给 `email_verified` 时，视为已验证。
  - `group:组名`，从 `groups` claim 读取，可以用 `--groups-claim` 改。
  - `sub:用户 ID`。
  - `*`：提供方认可的所有人。
- **安全**：
  - 使用授权码流程，并带 PKCE、state 和 nonce；ID token 的签名、issuer、audience 和有效期都会校验。
  - 浏览器端的登录状态存在一个用实例密钥加密的短期 cookie 里。
  - 登录成功后，控制台通过一次性的代码换取会话，会话令牌不会出现在 URL 里。
- **会话**：
  - 默认 12 小时，用 `sso.session_ttl` 调整。
  - `gr sso sessions` 列出会话，`gr sso signout ID` 强制退出；控制台"登录方式"页面也能做到。
  - 修改提供方的端点、Client ID 或放行规则，或停用、删除提供方，都会让通过它登录的会话立即失效。
- **审计**：每次登录，包括被拒绝的，都记入[审计日志](#审计日志)，操作者为 `sso:<提供方>:<邮箱>`。登录后的操作也用这个身份记录。
- **管理令牌**：部署时设置的管理令牌始终可以登录，所以配置出错时不会把自己锁在外面。

## 审计日志

Gitrepo 保管着各平台的凭据，所以"谁在什么时候改了什么"都有记录：

- **管理操作**：所有修改类 API 调用（新增、修改凭据、删除、签发 token、清除备份……），包括被拒绝的。记录内容为操作者、来源地址、路由和路径、HTTP 状态，以及一句说明，例如 `token ci (scopes read; repos acme/*)`、`changed credential`，被拒绝时是错误信息。**请求内容从不记录**，凭据、webhook URL 和 token 都不会出现在日志里。只读请求和未通过认证的请求不记录。
- **push**：Hub 接受的每次 push，包括推送者（token 名或 `ssh:公钥名`）、HTTPS 还是 SSH、来源地址，以及每个 ref 的变化。强推会标出 `(forced)`。push 到新地址自动建仓也会单独记一条（`create repository (push)`，列出由备份规则带来的镜像）：

```
$ gr audit --repo acme/app
ID  TIME                 ACTOR  VIA   CLIENT       ACTION             STATUS  DETAIL
12  2026-11-01 12:30:02  dev    http  203.0.113.7  git push acme/app  -       main d3f63368bfa9 → b4ef06c5f7ef (forced)
11  2026-11-01 12:29:40  admin  api   203.0.113.9  POST /api/repos/acme/app/backups/purge  200  purged 1 backup(s), 0 LFS object(s)
```

`gr audit` 支持 `--actor`、`--repo`、`--action`（子串匹配，如 `push`、`DELETE`、`targets`）和 `--before`（翻页）。控制台的"审计"页面和每个仓库页面的"操作记录"显示同样的内容。记录默认保留 365 天（`audit.retention`，`0` 表示永久）。

Gitrepo 在反向代理后面时，把代理地址写进 `trusted_proxies`，来源地址才会取自 `X-Forwarded-For`；不在列表里的对端发来的这个头会被忽略，防止伪造。

## CLI 速查

```
gr target  add|update|list|rm|check      平台账号
gr bind    ORG|'*' TARGET                新仓库的默认镜像
gr binding list|rm
gr repo    add|list|rm|import|set        （push 新地址也会自动建仓；import 从已有镜像导入或恢复；set 修改可见性）
gr remote  add|list|adopt|pause|resume|set|rm  单个仓库的镜像（--subdir、--branch、--tag 只同步部分内容）
gr sync    ORG/NAME [--overwrite] [--remote ID]
gr status  [ORG/NAME]
gr runs    ORG/NAME
gr user    add|list|set|passwd|rm      账户：用户名和密码，登录控制台，也可以做 git 凭据
gr token   create|list|rotate|end-grace|rm
gr key     add|list|rm                   SSH 公钥
gr ssh                                   SSH 地址与主机指纹
gr webhook add|list|test|enable|disable|rm
gr backup  list|restore|purge            被覆盖历史的隐藏备份
gr protect add|list|rm                   分支保护：禁止强推和删除，限定谁能推送
gr rules   add|set|list|rm|check         推送规则：提交说明、分支和标签名、作者邮箱、文件、密钥
gr hooks   install                       在本地仓库装钩子，提交和 push 前按 Hub 的推送规则检查
gr pull-url create|list|approve|set|rm   免凭据拉取地址：给只能填 git 地址的部署平台用，授权后只读
gr audit   [--repo] [--actor] [--action] 审计日志
gr release create|edit|upload|remove-file|publish|list|show|download|rm  发布到所有镜像的 Release
gr doctor                                部署自检：工具、public_url、磁盘、各平台凭据、镜像、边缘节点
gr sso     add|set|list|check|rm|sessions|signout  用 StackEnigma 或 OIDC 账号登录控制台
gr deploy  add|set|list|trigger|rm       部署钩子：分支有新提交时通知 StackEnigma 等平台
```

所有命令都支持 `--json`。`gr` 读取 `GITREPO_URL` 和 `GITREPO_TOKEN`。

## HTTP API

`/api/*` 和 `/metrics` 都需要 admin token（`Authorization: Bearer …`），通过[登录方式](#登录方式stackenigma--oidc)得到的会话也可以。例外：
- `/api/repos/{org}/{name}/releases…` 按仓库授权，修改需要 write 权限，读取与 clone 相同；
- 登录用的几个 `/api/sso/…` 接口，见下表。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| GET/POST | `/api/targets` | 列出 / 新增 target |
| GET/PATCH/DELETE | `/api/targets/{name}` | 查看 / 修改（含轮换凭据）/ 删除 |
| POST | `/api/targets/{name}/check` | 验证凭据 |
| GET/POST | `/api/bindings`，DELETE `/api/bindings/{id}` | 组织 → target 的默认规则 |
| GET/POST | `/api/protections`，DELETE `/api/protections/{id}` | 分支保护，`{"repos":"acme/*","ref":"main","deny_force":true,"deny_delete":true,"pushers":["ci"]}` |
| GET/POST | `/api/push-rules`，GET/PATCH/DELETE `/api/push-rules/{name}` | 推送规则，`{"name":"conv","repos":["acme/*"],"rules":{"message_regex":"…","prevent_secrets":true,"max_file_size":10485760},"enabled":true}` |
| GET | `/api/repos/{org}/{name}/push-rules` | 适用于这个仓库的推送规则（对仓库有读权限即可，`gr hooks install` 用它） |
| GET/POST | `/api/repos/{org}/{name}/pull-links`，GET `/api/pull-links` | 免凭据拉取地址，`{"note":"…","branches":["main"],"tags":false}`；创建时返回一次 `url` |
| POST | `/api/pull-links/{id}/approve` | 授权，`{"code":"6QX2-94DX","repo":"acme/web","branches":["main"],"allowed_ip":"","password":"…"}`（账号登录时要 `password`） |
| PATCH/DELETE | `/api/pull-links/{id}` | 修改 `note`、`branches`、`tags`、`allowed_ip`、`enabled`，或删除 |
| GET/POST | `/api/repos` | 列出 / 登记仓库 |
| GET/DELETE | `/api/repos/{org}/{name}` | 状态详情 / 注销（数据移入 trash） |
| PATCH | `/api/repos/{org}/{name}` | 修改可见性 `{"visibility":"private"}`，同时修改跟随仓库的镜像，返回各镜像的结果 |
| POST | `/api/repos/{org}/{name}/remotes` | 添加镜像；`"refs":["api:main","refs/tags/api-v*:refs/tags/v*"]`、`"subdir":"services/api"` 设置视图 |
| PATCH/DELETE | `/api/repos/{org}/{name}/remotes/{id}` | 暂停、恢复、改分叉策略、URL 或视图 / 移除 |
| POST | `/api/repos/{org}/{name}/sync` | 立即同步，`{"wait":true,"overwrite":false}` |
| POST | `/api/repos/{org}/{name}/import` | 从已有镜像导入或恢复，`{"target":"github","force":false}` |
| GET | `/api/repos/{org}/{name}/backups` | 列出备份 |
| POST | `/api/repos/{org}/{name}/backups/restore` | 把备份恢复成新分支，`{"backup":"refs/backup/…","branch":"可选"}` |
| POST | `/api/repos/{org}/{name}/backups/purge` | 彻底清除，`{"backups":[…]}` 或 `{"all":true}`，`"lfs":true` 同时清理无引用的 LFS 对象 |
| GET | `/api/repos/{org}/{name}/runs` | 同步历史 |
| GET | `/api/doctor` | 部署自检，返回各项检查（ok / warn / fail） |
| GET | `/api/audit` | 审计日志，新的在前；`?repo=&actor=&action=&limit=&before=`，返回 `next` 用于翻页 |
| GET/POST | `/api/repos/{org}/{name}/releases` | 列出 / 新建 Release，`{"tag":"v1.0","name":"…","body":"…","prerelease":false,"publish":true,"wait":true}`（需仓库 write 权限，下同） |
| GET/PATCH/DELETE | `/api/repos/{org}/{name}/releases/{tag}` | 查看（含各镜像状态）/ 修改 / 删除（`?hub_only=true` 只删 Hub 上的）。标签含 `/` 时写成 `%2F` |
| POST | `/api/repos/{org}/{name}/releases/{tag}/publish` | 发布或重新发布，`{"wait":true,"adopt":false,"force":false}` |
| PUT/GET/DELETE | `/api/repos/{org}/{name}/releases/{tag}/assets/{file}` | 上传（请求体即文件内容）/ 下载 / 删除附件 |
| GET/POST | `/api/tokens`，DELETE `/api/tokens/{id}` | 客户端 token |
| POST | `/api/github-app/start` | 一键创建 GitHub App：`{"target":"github","org":"acme","name":"gitrepo-example","base_url":""}`，返回要在浏览器里打开的地址（同时设置绑定浏览器的 cookie）；GitHub 回调 `/auth/github-app/created`、`/auth/github-app/installed` |
| POST | `/api/github-app/install` | `{"target":"github"}`：已创建但没有安装的 App 的安装地址 |
| GET | `/api/auth/status`（无需令牌） | 是否还没有账号（需要创建第一个） |
| POST | `/api/auth/setup`、`/api/auth/login`、`/api/auth/reset`（无需令牌） | 用管理令牌创建第一个账号 / 用户名密码登录，返回会话 / 用管理令牌重置密码 |
| GET | `/api/me`，POST `/api/me/password` | 当前身份 / 修改自己的密码（任何登录的账号） |
| GET/POST | `/api/users` | 账户，`{"username":"alice","password":"…","admin":true}` 或 `"scopes":["read"],"repos":["acme/*"]` |
| PATCH/DELETE | `/api/users/{name}`，POST `/api/users/{name}/password` | 修改权限、停用 / 删除 / 设置密码 |
| POST | `/api/tokens/{id}/rotate` | 轮换，`{"grace":"24h"}`（可选，最长 30d），返回新值 |
| DELETE | `/api/tokens/{id}/previous` | 提前作废轮换前的旧值 |
| GET/POST | `/api/webhooks`，PATCH/DELETE `/api/webhooks/{id}` | 出站通知 |
| GET/POST | `/api/ssh-keys`，DELETE `/api/ssh-keys/{id}` | SSH 公钥 |
| GET | `/api/ssh` | SSH 是否启用、地址、主机密钥与指纹 |
| POST | `/api/webhooks/{id}/test` | 发送测试投递 |
| GET/POST | `/api/repos/{org}/{name}/deploy-hooks` | 部署钩子，`{"name":"production","kind":"stackenigma","url":"…","secret":"whsec_…","token":"…","branch":"main","source":"github:acme/app"}` |
| PATCH/DELETE | `/api/repos/{org}/{name}/deploy-hooks/{id}` | 修改（未给的字段不变，`clear_secret`、`clear_token` 清除）/ 删除 |
| POST | `/api/repos/{org}/{name}/deploy-hooks/{id}/trigger` | 立即部署当前提交 |
| GET/POST | `/api/sso/providers` | 登录方式，`{"name":"stackenigma","kind":"stackenigma","issuer":"…","client_id":"…","client_secret":"…","allow":["*@example.com"]}` |
| GET/PATCH/DELETE | `/api/sso/providers/{name}` | 查看 / 修改 / 删除（修改放行规则或端点会结束已有会话） |
| POST | `/api/sso/providers/{name}/check` | 读取端点，返回回调地址 |
| GET | `/api/sso/sessions`，DELETE `/api/sso/sessions/{id}` | 当前会话 / 强制退出 |
| GET | `/api/sso/methods`（无需令牌） | 登录页显示的按钮 |
| POST | `/api/sso/exchange`、`/api/sso/logout`（无需管理权限） | 控制台用一次性代码换取会话 / 退出登录 |
| GET | `/auth/oidc/{name}/login`、`/auth/oidc/{name}/callback` | 浏览器登录流程 |
| GET | `/api/status` | 全部仓库概览 |
| GET | `/metrics` | Prometheus 指标 |
| GET | `/archive/{org}/{name}/{rev}.tar.gz`、`.zip` | 源码包（鉴权同 clone） |
| GET | `/healthz` | 健康检查 |
| GET | `/ui/` | Web 控制台（`/` 会重定向到这里） |

Git 地址：`/{org}/{name}.git`（smart HTTP，协议 v2）；启用 SSH 后还有 `ssh://git@<host>:<port>/{org}/{name}.git`。

## 只读边缘节点

Hub 在一个地区、开发者和 CI 在另一个地区（例如 Hub 在海外、用户在国内）时，可以在用户附近部署边缘节点，让 clone 和 fetch 走近路：

```bash
gr token create edge-shanghai --scopes edge          # 在 Hub 上签发
docker run -d -p 8080:8080 -v gitrepo-edge:/data \
  -e GITREPO_EDGE_UPSTREAM=https://git.example.com \
  -e GITREPO_EDGE_TOKEN=grp_… \
  -e GITREPO_SECRET_KEY="$(docker run --rm gitrepo:local keygen)" \
  -e GITREPO_PUBLIC_URL=https://git-sh.example.com \
  gitrepo:local serve
```

- **能做什么**：clone、fetch、源码包、LFS 下载都由边缘节点用本地副本处理（SSH 也可以读）。
- **鉴权**：和 Hub 一致。仓库可见性、token 和 SSH 公钥都复制到了边缘（只复制哈希）。Hub 的 admin token 不会复制。
- **Hub 不可达时**：读取照常可用，边缘重启后也能直接用本地副本提供服务。
- **写去哪里**：
  - push 会被 307 重定向到 Hub，git 会自动跟随。也可以把 push 地址直接设成 Hub：`git remote set-url --push origin https://git.example.com/acme/demo.git`。
  - LFS 上传会被转给 Hub。
  - 管理 API、控制台和 Release 都只在 Hub 上。
- **多快能看到新内容**：
  - 边缘对 Hub 做长轮询，Hub 上每次 push 或管理变更都会立即唤醒它，只 fetch 有变化的仓库。测试中，Hub 上 push 到边缘可读大约 0.1 秒。
  - 刚 push 完就从边缘 fetch，如果边缘正在拉这个仓库，会先等它拉完（最多 15 秒）。
  - token 被吊销、仓库被注销，也会在几秒内同步到边缘，即使边缘正在拉取大仓库也不受影响。
  - Hub 上清除了备份，或者删除仓库后用同一个名字重建，或者 Hub 从快照恢复，边缘会丢弃旧副本重新拉取，被清除、已删除或快照之后才有的内容不会再从边缘取到，按 SHA 也不行。重新拉取完成之前，这个仓库在边缘上返回 503。
- **LFS**：边缘第一次被请求某个对象时，从 Hub 下载并按 SHA-256 校验，之后都从本地提供。一次批量请求只向 Hub 查询一次，只为 Hub 上确实存在的对象给出下载链接，后台下载有并发上限；Hub 上没有的对象会被记住一小段时间（这个仓库有新 push 时立即失效），所以编造的对象 ID 不会让边缘反复请求 Hub。副本正在重建时，LFS 请求同样返回 503。
- **按区域路由**：给同一个域名配 GeoDNS，或者给不同地区各配一个域名，让读取落到最近的边缘节点，push 地址指向 Hub。
- **监控**：边缘的 `/healthz` 在尚未加载、或被 Hub 拒绝时返回 503。边缘的 `/metrics`（用边缘自己的 `GITREPO_ADMIN_TOKEN`）提供 `gitrepo_edge_ready`、`gitrepo_edge_last_update_timestamp_seconds`、`gitrepo_edge_pending_fetches`、`gitrepo_edge_upstream_ok`。
- **注意**：
  - edge token 能读所有仓库，也能拿到所有 token 的哈希，应只发给自己运维的节点。它不能限定仓库范围。
  - 在 Hub 上删除这个 token，边缘会停止服务。
  - 边缘和 Hub 之间请用 HTTPS。用明文 http 连接非本机的 Hub 时，边缘会在启动时警告。
  - 边缘自己的 `GITREPO_SECRET_KEY` 只用来签 LFS 下载链接，可以和 Hub 不同。
  - Hub 重启后，边缘会把每个仓库都检查一遍；没有变化的仓库 fetch 不会传任何数据。

## 运维

- **自检**：部署完、或者改了配置之后，运行 `gr doctor`。它让服务端从自己的角度检查一遍，有失败项时退出码为 1，可以放进监控脚本。检查内容：
  - git 和 git-lfs 是否可用；
  - 内部 socket 是否可达：push 后的同步、强推前的备份、push 审计和推送镜像用的凭据都经过它；
  - `public_url` 能否访问到本机，以及是不是明文 http；
  - 数据目录的剩余空间；
  - 每个平台凭据能否通过平台 API 验证（GitHub App 会实际换一次令牌），以及是否已过期或即将过期；
  - 是否有失败或分叉的镜像、投递失败的通知；
  - 各边缘节点最近一次同步的时间。
- **审计**：见[审计日志](#审计日志)。
- **数据目录**：`repos/`（bare 仓库，含 LFS 对象）、`gitrepo.db`（SQLite，WAL 模式）、`ssh/`（SSH 主机密钥）、`bundles/`（可随时重建）、`trash/`（注销的仓库）。服务运行时不要直接复制 `gitrepo.db`，用 `gitrepo backup`，见下文。
- **实例备份**：见[实例备份与恢复](#实例备份与恢复)。即使没有快照，代码也可以用 `gr repo import` 从任一镜像恢复，但凭据、token 和只在 Hub 上的仓库会丢失。
- **重试**：失败的镜像按 30s、1m、2m… 指数退避自动重试，上限 1h；巡检每 10 分钟全量检查一次，兜底 webhook 丢失和服务重启。
- **告警**：见[通知](#通知)。
- **监控**：`gitrepo_remote_state`、`gitrepo_remote_last_success_timestamp_seconds`、`gitrepo_remote_consecutive_failures`、`gitrepo_target_credential_expiry_timestamp_seconds`。建议对"上次成功同步距今多久"和 `state="diverged"` 设告警。
- **单实例**：Hub 是唯一权威源，按单实例运行。Gitrepo 自己的部署源请直接指向 GitHub，不要经过 Gitrepo。

### 实例备份与恢复

Hub 是唯一权威源，有些仓库可能没有镜像，所以要定期给整个实例做快照：

```bash
docker compose exec gitrepo gitrepo backup /data/snapshots/$(date +%F)
```

- 服务**不用停**。数据库用 SQLite 的 `VACUUM INTO` 复制，得到一致的副本。
- 每个仓库打成一个 `git bundle --all`，包括被覆盖历史的隐藏备份。bundle 先读 ref 再打包，期间的 push 要么完整包含，要么完全不包含。
- LFS 对象（能硬链接就硬链接）和 SSH 主机密钥也在快照里。
- `manifest.json` 最后写入：有它才是完整的快照。
- 快照目录权限为 `0700`。里面的凭据仍用 `GITREPO_SECRET_KEY` 加密，**快照不含这个密钥**，请把密钥单独保存。

快照目录可以直接复制到别处，例如 `rsync` 或对象存储。恢复到一个**全新的**数据目录：

```bash
docker run --rm -v gitrepo-data-new:/data -v /backups/2026-11-01:/snapshot:ro gitrepo:local restore /snapshot
```

恢复前会先校验每个 bundle，并核对 ref 和 LFS 对象的数量，然后用**原来的** `GITREPO_SECRET_KEY` 启动服务。目标数据目录里已有数据库或仓库时，恢复会拒绝执行，不会覆盖现有实例。恢复后的 Hub 会让所有边缘节点丢弃副本、重新拉取，快照之后才 push 的内容不会继续留在边缘上。

配置文件示例见 [`deploy/gitrepo.example.yaml`](deploy/gitrepo.example.yaml)，实现上与原设计的差异见 [`docs/design-notes.md`](docs/design-notes.md)。

## 路线图

- **M1（已完成）**：target / binding / token，push 自动建仓，pre/post-receive，force-with-lease 同步，分叉检测与备份，巡检与重试，`gr status`。
- **M2**：~~出站 webhook 与告警~~、~~Web 控制台~~（已完成）。
- **M3**：~~源码包~~、~~bundle-uri~~、~~只读边缘节点~~、~~按区域读取路由~~（已完成，路由用 GeoDNS 或分区域域名，见[只读边缘节点](#只读边缘节点)）。
- **M4**：~~Gitea / Forgejo 适配器~~、~~Git LFS~~、~~Gitee 适配器~~、~~同步 Release~~（已完成）。

## 发布

1. 把 [`CHANGELOG.md`](CHANGELOG.md) 里 `## Unreleased` 下的内容移到新版本号的标题下（例如 `## v0.2.0`）并提交；
2. 推送同名标签：`git tag -a v0.2.0 -m v0.2.0 && git push origin v0.2.0`。

`.github/workflows/release.yml` 随后会：

- 运行测试；
- 构建 Linux、macOS 的 amd64、arm64 二进制，以及 Windows 版的 `gr.exe`，连同 `SHA256SUMS` 发布到 GitHub Release，说明取自 CHANGELOG 对应的那一节；
- 构建多架构 Docker 镜像，推送到 `ghcr.io/qwq-inc/gitrepo:<标签>` 和 `:latest`。

## 开发

```bash
make test     # go test -race ./...（端到端测试会启动真实的 git http-backend）
make build    # bin/gitrepo, bin/gr
```

各平台在测试里用的是模拟 API。另有一组只读的契约测试，用真实平台的公开 API 核对这些模拟是否和实际一致，包括 GitLab.com、Codeberg（Forgejo）、Gitee，GitHub 可选。它们需要联网，默认跳过：

```bash
GITREPO_CONTRACT=1 go test ./internal/provider -run Contract -v
GITREPO_CONTRACT=1 GITREPO_CONTRACT_GITHUB=owner/repo GITHUB_TOKEN=… go test ./internal/provider -run Contract -v
```

Web 控制台在 `internal/webui/static`，不需要构建步骤。`ui.css` 是设计体系（颜色变量、按钮、输入框、表格、弹窗等），`app.css` 是各页面的布局，只使用 `ui.css` 的变量。配色以蓝色为主色，灰色和白色为底，有浅色和深色两套。

许可证：Apache-2.0。字体 Geist / Geist Mono 采用 SIL Open Font License 1.1，署名见 [`internal/webui/static/NOTICE.txt`](internal/webui/static/NOTICE.txt)。
