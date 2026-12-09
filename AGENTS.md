## CI 精简约定（用户于 2026-12-04 明确要求，优先于下文旧验收要求）

- 日常 CI 目标为首次 job 开始到末个 job 结束尽量不超过 5 分钟，不包含排队。冷构建如超过目标先优化缓存，不设置 5 分钟硬杀制造失败重跑。
- 一次源码提交只构建一次发布制品，复用依赖与编译缓存；默认只做短 HTTP 健康、静态资源、鉴权及本次相关的小检查。
- 界面验证默认改为 HTTP，不安装/启动 Chromium、Playwright、Selenium，不做截图或桌面/手机双矩阵。全量测试、race、性能对比、旧版重建、迁移矩阵、长时间空闲/重试观察只在用户明确要求或本次具体问题需要时单独执行。
- 不以格式、覆盖率、固定资源数字、历史回执、完整旧测试矩阵等增加日常准入门槛；真实构建错误、HTTP 失败、错误版本或损坏制品仍需修复。不得伪造未执行检查通过。
- 修改先集中完成静态审查与轻量检查，再批量提交；push 后用 gci build 复用同一请求，失败先定位同源问题，不逐项重跑或追加 dispatch。
- 保留完整源码 SHA、产物摘要、正式发布入口、现有发布/数据锁和必要健康检查。精简 CI 不改变生产账号数据、当前业务保护或应用功能。

Sub2 日常升级：合并择优上游，追加当前个性化，单次 CI debug 构建，再用隔离 HTTP 做小验证。默认不要求旧全套 backend/race/lint、cache-only 预构建或重复 trusted-cache 构建；详细旧发布器合同仅按现行消费者需要使用。

# Sub2API Server Agent Rules

编辑前读取本文件与 `BRANCH_DEPLOYMENT.md`，先看本次相关实现和测试。

- `main` 是 `upstream/main` 的干净镜像；定制和交付文件只在 `debug` / `mine`。合并择优，保留当前有价值的个性化；不为固定提交数量重写历史。
- 本机只编辑、静态检查和运行已有制品。依赖安装、编译、编译型测试、镜像与发布包构建统一用 GitHub-hosted CI。
- `debug` 的普通源码提交构建一次，使用缓存；对同一 digest 做隔离 HTTP 健康、setup 和首页验证。全量测试、race、浏览器、旧版对照、长观察按本次需要显式选择。
- push 后用 `gci build docker-branch.yml --ref debug --repo WesPerez/sub2api` 复用自动请求。仅明确无自动请求且需要该 SHA 制品时 dispatch 一次，跟踪原 request ID。
- `mine` 不重新构建。最终已审查源码对齐 `debug` / `mine`；源码交付不等于生产部署。纯文档修改标注 `[skip ci]`，与下一次业务更新一并构建。
- 生产为 systemd 原生服务 `sub2api-native.service`，正式入口 `/usr/local/sbin/sub2api-native-update`。不恢复旧 Docker Compose、固定 bridge 地址或旧 debug 容器。
- 生产发布继续绑定完整源码 SHA、同 digest promotion、真实验证材料的 SHA256、托管原生包和打包仓 SHA。实际参数见 `BRANCH_DEPLOYMENT.md`。保留发布锁、备份、迁移保护及短 HTTP 验收，不伪造未执行检查。
- 检查当前监听和 systemd 后选择隔离验证地址；临时状态不得使用生产数据库、账号或付费 provider。生产 Router 不指向 debug Sub2。Router 的独立发布与活动连接保护沿用 Router 正式入口。
- 正常应用更新不重建 PostgreSQL、Redis，不改变账号数据、代理身份或现有服务端口。未知写入先对账，不重放业务请求。
- `/root/sub2api-repo` 是 canonical 源码目录。无本地修改或其他任务占用时快进到已发布 SHA；存在未提交或独有改动时保留并说明，不覆盖。报告源码 SHA 与实际运行 SHA/digest 各自状态。
