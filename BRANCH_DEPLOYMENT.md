# Sub2API 分支与原生交付

`main` 只快进镜像上游；`debug` / `mine` 保留审查后的个性化。历史与模块见 `docs/customizations.md`。

## 日常 CI

推送前，对照本轮上游基线检查候选提交列表和最终 diff，确保上游基线之上保持 4 条线性模块提交（代理身份、账号管理、网关链路、运行与交付），相关实现、修正和测试已 force 整合进对应模块，不留下模块外补丁或历史 merge 链。审查后若再改源码，先更新所属模块，再核对最终源码与验证材料、制品身份一致。

源码 push `debug` 后，用 `gci build docker-branch.yml --ref debug --repo WesPerez/sub2api` 找到同次自动请求并等待原 ID。仅明确没有自动请求且任务需要制品时，用一次 `gci dispatch docker-branch.yml --ref debug --repo WesPerez/sub2api`。

`docker-branch.yml` 只构建一次 exact-SHA debug 镜像并核对来源和摘要。默认构建只编译和打包，不在打包阶段运行单元、集成、lint 或协议专项测试。需要专项检查时单独调用 `backend-ci.yml`。生产发布保留制品身份、摘要、排空、恢复和健康检查。

`debug-image-metadata` 绑定源码 SHA、来源请求和镜像 digest。可变 debug 标签只供发现，交付使用完整 SHA 与 digest。正式 `mine` 不重新构建。纯文档提交用 `[skip ci]`，避免单独镜像周期；下一次源码更新正常构建自己的 SHA。

## 生产交付

生产由 `sub2api-native.service` 运行，程序位于 `/opt/sub2api/current`，正式入口为 `/usr/local/sbin/sub2api-native-update`。旧 Compose、bridge 与常驻 debug 指令已退役。源码对齐不代表生产已更新。

1. 保存这次 debug CI 已执行的制品核验事实，包含完整源码 SHA、digest、来源 request/run ID、实际通过项和未验证项。计算该文件 SHA256；旧矩阵不是普通发布前置，不把未运行项写成通过。
2. 对齐已审查的 `mine` 与 `debug`，用 `gci dispatch promote-debug-image.yml --ref mine --repo WesPerez/sub2api` 传入 `expected_revision`、`source_digest`、`source_run_id`、`verification_evidence_sha256`。promotion 只复制同一 digest，不重编译，不手工 retag。
3. 从当前运行目录读取 baseline，使用已 promotion 的完整 revision 和 digest，按需调用一次 `gci dispatch sub2-native.yml --ref main --repo WesPerez/server-scheduled-tasks -f revision="$REVISION" -f digest="$DIGEST" -f baseline="$(basename "$(readlink -f /opt/sub2api/current)")"`。跟随原请求，从同一镜像提取 `sub2-native-linux-amd64`，不提交版本清单或重复编译。
4. 常规交付核对第 1 步的原始文件与 promotion 摘要后，以 root 将同一材料原子替换到 `/opt/sub2api/deployment/approved.json`，权限 0600。`release-watch@sub2.timer` 匹配正式分支、基线和两份控制器回执后调用正式更新器。核对日志、实际版本和健康，不并行手动发布。

需要变更更新器、传迁移参数或使用非控制器回执时，先暂停定时器并等在途发布结束。更新器有变动时从同一已核验制品执行 bootstrap。以下为人工检查示例，复用相同的身份和制品执行授权的 `apply`，核实事务与健康后再恢复定时器。

```bash
/usr/local/sbin/sub2api-native-update check \
  --revision '<Sub2完整SHA>' --digest sha256:'<镜像digest>' \
  --promotion-run '<request-UUID 或纯数字来源run-ID>' --verification-sha256 '<验证文件SHA256>' \
  --run-id '<request-UUID 或纯数字原生包run-ID>' --packaging-sha '<server-scheduled-tasks完整SHA>'
```

原生更新器验证 promotion、托管制品、打包仓 SHA、打包时记录的当前 baseline 和更新器字节一致性，再持既有发布/数据锁，确认线上仍是该 baseline 后备份并切换，最终核验 HTTP 和实际运行版本。提交历史不要求保留旧生产 SHA 的祖先链。它接收验证材料摘要，调用者须核对真实材料；不把摘要字符串等同于已验证旧矩阵。生产 PostgreSQL、Redis 不因应用更新重建。

CI 控制器请求使用完整 `request-UUID`；真实来源 run 使用纯数字，不能传裸 UUID 或冒用 builder run。源码和生产版本分别记录。纯历史/文档整理用 `[skip ci]`，不重新编译或修改旧镜像身份。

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

OpenAI Responses 普通首输出期限由 `gateway.openai_first_output_timeout_seconds` 控制；`high`、`xhigh`、`max` 可用 `gateway.openai_high_effort_first_output_timeout_seconds` 覆盖，设为 `0` 时继承普通期限。目标配置为普通 `30` 秒、高思考 `0` 秒。首输出或流空闲超时按原生流超时策略处理，失败后最多额外切换一个账号；账号健康影响由 `stream_timeout_settings` 决定。超时不会创建专用会话排除，结构化 `session_binding_invalidated` 冲突仍按其独立规则处理。客户端取消或已交付语义输出时不重放请求。明确模型拒绝按既有安全换号条件与模型端点策略处理。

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
