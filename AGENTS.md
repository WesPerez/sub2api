# Sub2API 开发与升级

- 先读 `BRANCH_DEPLOYMENT.md`。`main` 保持干净上游；在目标上游之上择优整合当前个性化，按模块汇总提交，修正与测试归入对应模块。不要累计逐次补丁和混杂合并提交；模块数量由实际职责决定。
- 集中完成本轮静态审查再推 `debug`。依赖安装、编译与发布包统一 GitHub-hosted CI；一次源码只构建一个 debug 制品，复用缓存，对同 digest 做短 HTTP 健康、setup、首页、鉴权及直接相关的小检查。日常目标约五分钟，不设五分钟硬杀。
- push 后 `gci build docker-branch.yml --ref debug --repo WesPerez/sub2api` 复用自动请求，等待原 ID；只有明确无请求且需要制品时 dispatch 一次。全量/race/性能/迁移矩阵/浏览器/长观察按本次具体需要选择。
- `mine` 对齐验证后的 `debug`，不重新编译。正常升级用正式 `/usr/local/sbin/sub2api-native-update` 交付到 `sub2api-native.service`；保留 SHA、digest、来源回执、同 digest promotion、发布/数据锁、备份与迁移保护。
- 纯历史与文档整理使用 `[skip ci]`；保存旧新 SHA/tree 对应，完整 tree 相同时复用真实验证事实，不重标旧镜像或生产版本。历史推送用精确旧 SHA 的 lease 原子更新 `debug/mine`；发布源码保留固定引用。
- 按当前 diff 保留 Resin 稳定身份、账号与日志工具和权限边界、网关 reasoning/流恢复/取消预算及运行兼容。上游更好则采用上游；不恢复撤销的全局账号默认值、私有余额接口、历史归档功能或旧矩阵门槛。
- `/root/sub2api-repo` 为 canonical 源码目录。任务完成时同步到已交付源码；已有改动或其他任务占用则保留并说明。源码 SHA 与实际运行 SHA 分别报告。
- 保留生产数据库、Redis、账号、代理身份、端口和正式锁；临时验证使用隔离数据。需要浏览器时只用正式共享 browser-service。Router 与 Egress 继续走各自正式入口及连接保护，不把生产 Router 指向 debug Sub2。

- 行为改动先以近期请求与定点复现确认问题；同步职责 PRD、流程图、公共方法和正反例。复用既有选号、预算、取消、错误分类和发送链，不按错误文案另造重试器。
- Router负责历史/协议兼容及模型降级；Sub2负责账号/端点选择。明确模型拒绝只作请求内跨端点软偏好，不能永久封站；未知结果、已输出内容和硬归属不得重放。
- 发布必须覆盖直连管理和模型入口的接单屏障，真实在途归零再停写迁移；排空超时延期。压缩模型链、账号排除期等既定策略只在有证据时调整。
