# Sub2API 分支与原生交付

`main` 只快进镜像上游；`debug` / `mine` 保留审查后的个性化。历史与模块见 `docs/customizations.md`。

## 日常 CI

推送前，对照本轮上游基线检查候选提交列表和最终 diff，确保上游基线之上保持 4 条线性模块提交（代理身份、账号管理、网关链路、运行与交付），相关实现、修正和测试已 force 整合进对应模块，不留下模块外补丁或历史 merge 链。审查后若再改源码，先更新所属模块，再核对最终源码与验证材料、制品身份一致。

源码 push `debug` 后，用 `gci build docker-branch.yml --ref debug --repo WesPerez/sub2api` 找到同次自动请求并等待原 ID。仅明确没有自动请求且任务需要制品时，用一次 `gci dispatch docker-branch.yml --ref debug --repo WesPerez/sub2api`。

`docker-branch.yml` 只构建一次 exact-SHA debug 镜像并核对来源和摘要。默认构建只编译和打包，不在打包阶段运行单元、集成、lint 或协议专项测试。需要专项检查时单独调用 `backend-ci.yml`。生产发布保留制品身份、摘要、排空、恢复和健康检查。

`debug-image-metadata` 绑定源码 SHA、来源请求和镜像 digest。可变 debug 标签只供发现，交付使用完整 SHA 与 digest。GHCR 写入标签后如暂时查不到，最多再读取 4 次，间隔为 1、2、4、8 秒。摘要不符立即失败，回读期间不重复写标签。正式 `mine` 不重新构建。纯文档提交用 `[skip ci]`，避免单独镜像周期；下一次源码更新正常构建自己的 SHA。

## 生产交付

生产由 `sub2api-native.service` 运行，程序位于 `/opt/sub2api/current`，正式入口为 `/usr/local/sbin/sub2api-native-update`。旧 Compose、bridge 与常驻 debug 指令已退役。源码对齐不代表生产已更新。

1. 保存这次 debug CI 已执行的制品核验事实，包含完整源码 SHA、digest、来源 request/run ID、实际通过项和未验证项。计算该文件 SHA256；旧矩阵不是普通发布前置，不把未运行项写成通过。
2. 对齐已审查的 `mine` 与 `debug`，用 `gci dispatch promote-debug-image.yml --ref mine --repo WesPerez/sub2api` 传入 `expected_revision`、`source_digest`、`source_run_id`、`verification_evidence_sha256`。promotion 只复制同一 digest，不重编译，不手工 retag。
3. 从当前运行目录读取 baseline，使用已 promotion 的完整 revision 和 digest，按需调用一次 `gci dispatch sub2-native.yml --ref main --repo WesPerez/server-scheduled-tasks -f revision="$REVISION" -f digest="$DIGEST" -f baseline="$(basename "$(readlink -f /opt/sub2api/current)")"`。跟随原请求，从同一镜像提取 `sub2-native-linux-amd64`，不提交版本清单或重复编译。
4. 常规交付核对第 1 步的原始文件与 promotion 摘要后，以 root 将同一材料原子替换到 `/opt/sub2api/deployment/approved.json`，权限 0600。`release-watch@sub2.timer` 匹配正式分支、基线和两份控制器回执后调用正式更新器。核对日志、实际版本和健康，不并行手动发布。

需要变更更新器、传迁移参数或使用非控制器回执时，先暂停定时器并等在途发布结束。正式更新器仅校验包内 `SHA256SUMS`（含 `update.py`）并切换应用版本，`apply` 不自更新宿主的 `/usr/local/sbin/sub2api-native-update`；需要更新宿主更新器本身时，核对已验证打包仓提交与 `SHA256SUMS` 后以 root 原子替换 `/usr/local/sbin/sub2api-native-update`，再执行校验与应用。以下为人工检查示例，复用相同的身份和制品执行授权的 `apply`，核实事务与健康后再恢复定时器。

```bash
/usr/local/sbin/sub2api-native-update check \
  --revision '<Sub2完整SHA>' --digest sha256:'<镜像digest>' \
  --promotion-run '<request-UUID 或纯数字来源run-ID>' --verification-sha256 '<验证文件SHA256>' \
  --run-id '<request-UUID 或纯数字原生包run-ID>' --packaging-sha '<server-scheduled-tasks完整SHA>'
```

原生更新器验证 promotion、托管制品、打包仓 SHA、包内成员摘要和打包时记录的当前 baseline，再持既有发布/数据锁，确认线上仍是该 baseline 后备份并切换，最终核验 HTTP 和实际运行版本。提交历史不要求保留旧生产 SHA 的祖先链。它接收验证材料摘要，调用者须核对真实材料；不把摘要字符串等同于已验证旧矩阵。生产 PostgreSQL、Redis 不因应用更新重建。

CI 控制器请求使用完整 `request-UUID`；真实来源 run 使用纯数字，不能传裸 UUID 或冒用 builder run。源码和生产版本分别记录。纯历史/文档整理用 `[skip ci]`，不重新编译或修改旧镜像身份。

## 运行隔离

当前版本与端口由 systemd、监听和发布回执核对，历史 baseline 文件不是实时依据。Sub2 生产入口通常为 `127.0.0.1:13080`，Router 正式双槽为 `13082` / `13083`。按需隔离验证选空闲端口与临时状态，不连接生产账号、不发付费 provider 请求。生产 Router 不指向 debug Sub2；Router 更新走其自己的正式发布与连接保护流程。

## 发布排空与网关连续性

首次从单进程切换、兼容摘要缺失或变化时走停写流程。构建把版本、迁移及执行器、进程启动与配置、依赖声明的 Git 树摘要写入镜像 `resources/native-reload.sha256`。仅在上游 supervisor 已运行且摘要相同时，更新器在线备份、原子切换 `current` 后调用上游 `systemctl reload`。新 worker READY 后接新连接，旧 worker 按上游时限排空。通过新 Boot ID、实际 worker 版本与旧进程退出确认切换。重叠启动遇到待执行 SQL 会退出，需安排停写发布。

停写发布时，Sub2 设置 `SUB2_RELEASE_DRAIN_FILE=/run/sub2api-release/drain.json`，Router读取同一标记。更新器持正式锁创建唯一owner标记；Sub2最外层拒绝新的业务请求，已接收的HTTP/SSE/WebSocket继续结束，回环 `/internal/release-status` 提供PID、owner、在途数。Router有界等待。排空超时撤销本次标记并延期；候选迁移失败保留门禁与journal。

```mermaid
flowchart LR
  lock[正式锁与制品核验] --> compatible{已托管且兼容摘要相同}
  compatible -->|是| reload[在线备份与上游蓝绿切换]
  reload --> verify[新进程健康且旧进程退出]
  compatible -->|否| gate[关闭新请求入口]
  gate --> active{真实在途归零}
  active -->|否且超时| defer[撤销本次门禁并延期]
  active -->|是| stop[停写与备份]
  stop --> migrate[切换与迁移]
  migrate --> healthy{版本与门禁健康}
  healthy -->|是| resume[清除本owner标记并恢复接单]
  healthy -->|否| hold[保留数据与门禁待核]
```

OpenAI Responses 普通首输出期限由 `gateway.openai_first_output_timeout_seconds` 控制。`high`、`xhigh`、`max`、`persistent` 可用 `gateway.openai_high_effort_first_output_timeout_seconds` 覆盖，设为 `0` 时继承普通期限。目标配置为普通 `30` 秒、高思考 `0` 秒。原生 Responses、Responses 转 Messages（含上游流式聚合）和 Chat 回退的流式请求共用首输出设置。转换链从本次转发起等待响应头与有效事件，心跳、空白和空生命周期不续期。完成预读后按原字节交付转换器。签名、未知事件和终态结束预读，不作为可重放依据。模型有进展后保留原有流空闲与断连计费排空。Messages 转换的首 token 记录文本、思考或工具进展，日志另记首事件与预读用时。直连 Responses 首输出超时仅对明确 `store=false` 且无远端状态、托管工具的可迁移请求换号。`gateway.openai_first_output_timeout_max_switches` 默认允许换号 1 次，可设置为 1 到 3 次，仍受请求总换号上限约束。健康影响由 `stream_timeout_settings` 决定。

直连的原生与透传 Responses 沿用保守的无计量空结果恢复。Router 受管的 Responses 保留完整终态与用量，首输出超时和空完成统一由 Router 决策。OpenAI 与通用入口清洗本机协作头 `X-Router-First-Output`，只接受不带代理来源头的回环连接。随机标识、API key 和请求摘要匹配后，后续尝试最多等待 250 毫秒确认本地结束。首轮 `.1`，普通重试 `.2`，兼容旧版两次纯超时的短恢复 `.3`，明确空完成的第二次 `.e`。后两者必须有上一次的本地记录和可迁移原请求，记录缺失时拒绝。仅当 Router 确认未交付内容且 Sub2 独立记录到成功空终态，才允许带用量或仅隐藏推理的空结果恢复。正文、工具、拒绝、冲突终态和在途排空均禁止此恢复。每次记录限消费一次，进程内最多 2048 条、90 秒有效，在途请求及计费排空结束前不按过期清理。旧版普通第二次派发在记录缺失时仍服从 Router 决策。取消不能证明上游未计费。

本机 Router 为可迁移的普通流逐次传递 `X-Router-First-Output-Deadline-Ms`，两个 Responses 入口读取后清除。仅接收单值、未来 30 秒内的 Unix 毫秒时间，沿用协作头来源检查。该值只缩短已启用的首输出时钟，不放宽请求资格，不延长直连或高思考配置。响应头和预读共享同一期限，最多预留 150 毫秒回送判断，原生流已有半帧时可利用其中四分之三等分隔符。仅受信本机 Router 可同时传入单值 `X-Router-Event-Grace-Ms`（1 至 3000 毫秒）。两个入口均先移除此头，续读时长不参与重试身份。仅原生 Responses 在首事件已开始且仍未完成时发送内部 SSE 响应头、`X-Sub2-Event-Pending` 与禁止重试回执，暂存内容继续留在原连接，最迟到原期限加约定时长，任何字节均不续期。未完成则结束本次响应，由 Router 处理未知结果。旧调用方和转换链保持原期限。完整有效事件立即交付，原生流不因心跳提交响应。结果未知且未提交时返回不可重试的 `incomplete_upstream_event`。纯超时仅在未观察到进展且可迁移时向 Router 回内部 504 和安全回执。普通请求最多两次各 30 秒，耗尽由 Router 以流内失败交回客户端，不启用旧版第三次派发。

有可信截止时间、可迁移的普通 Router 流（`.1`、`.2`）在用户和账号准入阶段共享剩余时间。排队不向回环 Router 提交心跳，已开始的流不受准入时钟截断。到期退出队列，转发前复查。两个入口均读取并移除 `X-Router-Admission-Receipt`。仅上述可信请求带单值 `1` 时，准入从剩余时间预留五分之一、最多 150 毫秒回送结果。未进入转发的超时返回请求级 504 `admission_timeout`，不签发安全重试头。已进入转发后禁止签发纯准入回执。OpenAI 首输出窗口因本地准入消耗至少一半而缩短时，保留原有首输出超时与安全重试判断，协商后向 Router 标记请求级 `first_output_timeout`。Router 仍按原双窗处理，两类本地原因均不触发候选冷却。未协商时保留原回执行为，纯准入超时等到截止后 10 毫秒才向仍连接的调用方返回兜底状态。

同一服务进程内，上述账号等待按入队顺序尝试，释放后唤醒队首，Redis 仍独立授槽并限制等待人数。进程总登记上限 2048，溢出沿用有界轮询。用户槽、其他协议及排空中的旧进程不共享此顺序。OpenAI 批量负载调度中，粘性账号忙且首次读到无人等待时，选号阶段在锁内预留本进程队首。准入沿用该位置，取消、到期或放弃选号时释放。后续并发即便也读到零，只要已有队首，便可与已排队或普通第二窗的情形一样，对最多三个候选复核并尝试即时拿槽。缓存与数据库按账号、凭据、并发、调度资格及实际路由和计费参数复查，正常使用更新 `updated_at` 不阻断借槽。转发使用数据库复查后的账号。仅限同组、同上游地址、代理配置、优先级、模型、协议和计费条件匹配的 API Key，保留原绑定。已有重试偏好、排除集、利润门、混池、影子账号或启用请求头覆写等情形不走新增借槽路径。无合适空位则保留原等待计划。原有队列满时的处理不变。派发日志的 `user_slot_ms`、`account_slot_ms` 记录准入调用耗时，后者不含调度器内部选号。OpenAI 的 `capacity_spillover` 只标识本次新增的借槽路径。

重试沿用原调度约束，优先避开已尝试的端点、账号，无其他资源时回退。断流或损坏输出只为相同 key 和请求摘要保存 90 秒的选号偏好，最多 1024 条，不主动发送请求。Gemini 原生转换按有效内容和工具记录首进展，受管流缺少 finish reason 时保留已有用量并报告中断。受管 Gemini 和 Messages 在生成前随客户端取消，生成后沿用有界计费排空。日志 `responses.forward_finished` 记录共享期限、是否进入上游流、首个进展类别、残缺事件、是否写出、生成、断连、空终态与转发结果，重试拒绝另记固定原因。写出仅代表网关写入，不保证客户端收全，最终费用以用量和计费记录为准。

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
