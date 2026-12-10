# Sub2API 分支与原生交付

`main` 只快进镜像上游；`debug` / `mine` 保留审查后的个性化。在目标上游之上择优整合当前有效差异，按模块汇总提交；相关修正和测试归入同一模块，数量由实际职责决定。历史与模块见 `docs/customizations.md`。

## 日常 CI

源码 push `debug` 后，用 `gci build docker-branch.yml --ref debug --repo WesPerez/sub2api` 找到同次自动请求并等待原 ID。仅明确没有自动请求且任务需要制品时，用一次 `gci dispatch docker-branch.yml --ref debug --repo WesPerez/sub2api`。

`docker-branch.yml` 只构建一次 exact-SHA debug 镜像，随后对同一 digest 做隔离 HTTP `/health`、`/setup/status` 和首页验证；`extended` 专项只按需开启。不默认执行全量测试、浏览器矩阵、旧版重建或长观察。按变更风险选择必要检查，复用缓存和同一制品，避免重复构建与无关矩阵；不设统一分钟目标。

`debug-image-metadata` 绑定源码 SHA、来源请求和镜像 digest。可变 debug 标签只供发现，交付使用完整 SHA 与 digest。正式 `mine` 不重新构建。纯文档提交用 `[skip ci]`，避免单独镜像周期；下一次源码更新正常构建自己的 SHA。

## 生产交付

生产由 `sub2api-native.service` 运行，程序位于 `/opt/sub2api/current`，正式入口为 `/usr/local/sbin/sub2api-native-update`。旧 Compose、bridge 与常驻 debug 指令已退役。源码对齐不代表生产已更新。

1. 保存这次 debug CI 已执行的 HTTP 和制品验证事实，包含完整源码 SHA、digest、来源 request/run ID、实际通过项和未验证项。计算该文件 SHA256；旧矩阵不是普通发布前置，不把未运行项写成通过。
2. 对齐已审查的 `mine` 与 `debug`，用 `gci dispatch promote-debug-image.yml --ref mine --repo WesPerez/sub2api` 传入 `expected_revision`、`source_digest`、`source_run_id`、`verification_evidence_sha256`。promotion 只复制同一 digest，不重编译，不手工 retag。
3. 在 `WesPerez/native-deployment-checks` 更新 `sub2/images.json`：baseline 使用当前运行版本及 digest，candidate 使用同一个已验证版本及 digest。集中 push `main`，以 `gci build sub2-native.yml --ref main --repo WesPerez/native-deployment-checks` 等待同次请求。它只从已有镜像提取二进制，默认短 HTTP 与鉴权检查；生命周期相关时显式启用 `extended` 重启/共存专项，生成 `sub2-native-linux-amd64`，不重新编译应用。
4. 重新核对本地验证文件的 SHA256 与 promotion 回执一致，使用以下相同参数先 `check`、再在已授权发布范围内 `apply`：

```bash
/usr/local/sbin/sub2api-native-update check \
  --revision '<Sub2完整SHA>' --digest sha256:'<镜像digest>' \
  --promotion-run '<request-UUID 或纯数字来源run-ID>' --verification-sha256 '<验证文件SHA256>' \
  --run-id '<request-UUID 或纯数字原生包run-ID>' --packaging-sha '<native-deployment-checks完整SHA>'
```

原生更新器验证 promotion、托管制品、打包仓 SHA、当前 baseline、更新器字节一致性及源码连续性（正常祖先关系，或经独立 tree 校验的历史整理 checkpoint），再持既有发布/数据锁、备份并切换，最终核验 HTTP 和实际运行版本。它接收验证材料摘要，调用者须核对真实材料；不把摘要字符串等同于已验证旧矩阵。生产 PostgreSQL、Redis 不因应用更新重建。

CI 控制器请求使用完整 `request-UUID`；真实来源 run 使用纯数字，不能传裸 UUID 或冒用 builder run。源码和生产版本分别记录。纯历史/文档整理用 `[skip ci]`，保留同 tree checkpoint 与已发布源码引用；不重新编译或修改旧镜像身份。后续升级在构建前完成模块整理。

## 运行隔离

当前版本与端口由 systemd、监听和发布回执核对，历史 baseline 文件不是实时依据。Sub2 生产入口通常为 `127.0.0.1:13080`，Router 正式双槽为 `13082` / `13083`。按需隔离验证选空闲端口与临时状态，不连接生产账号、不发付费 provider 请求。生产 Router 不指向 debug Sub2；Router 更新走其自己的正式发布与连接保护流程。

## 发布排空与网关连续性

Sub2设置 `SUB2_RELEASE_DRAIN_FILE=/run/sub2api-release/drain.json`，Router读取同一标记。更新器持正式锁创建唯一owner标记；Sub2最外层拒绝新的业务请求，已接收的HTTP/SSE/WebSocket继续结束，回环 `/internal/release-status` 提供PID、owner、在途数。Router有界等待。排空超时撤销本次标记并延期；候选迁移失败保留门禁与journal。首次旧版无接口时显式 `--bootstrap-drain`，仅阻止13080新TCP，等旧连接自然清空，不强杀。

```mermaid
flowchart LR
  lock[正式锁与制品核验] --> gate[关闭新请求入口]
  gate --> active{真实在途归零}
  active -->|否且超时| defer[撤销本次门禁并延期]
  active -->|是| stop[停写与备份]
  stop --> migrate[切换与迁移]
  migrate --> healthy{版本与门禁健康}
  healthy -->|是| resume[清除本owner标记并恢复接单]
  healthy -->|否| hold[保留数据与门禁待核]
```

HTTP Responses对本请求确认的首输出超时按普通账号切换上限重选，并受共享首输出预算、客户端取消和已交付输出边界约束；不把超时写成账号或跨请求会话冷却。独立的结构化 `session_binding_invalidated` 冲突仍保留作用域化会话排除。明确模型拒绝按既有安全换号条件与模型端点策略处理。

## API-Key Upstream Routing


Fixed Egress profiles are exceptional. Use one only when a transformation must
see the final provider request after Sub2API has selected an account and
performed a protocol bridge. The current example is a DeepSeek Responses-to-
Chat bridge that must repair the final Chat tool-continuation body. Generic
provider routing, proxy identity, SSE handling, and client compatibility are
not sufficient reasons to move an account behind Egress.

Prepare and switch multiple accounts with the Router repository's
`scripts/egress_profile_migration.py`. `prepare` atomically installs the
root-owned profile manifest and proxy-reconcile exemptions without changing an
account. After the exact-digest Egress is healthy and ready, `switch` updates
the accounts through the Sub2 Admin API under the reconcile lock and records a
0600 recovery manifest. It preserves all redacted non-sensitive credentials,
relies on Sub2's merge rule to retain API keys, and restores accounts and files
in reverse order on failure. Do not hand-edit each account between separate
deployments. OAuth, quota, WS, billing, and account hydration proxy identity
remain Sub2 responsibilities; the API-key HTTP Provider leg moves to Egress.
