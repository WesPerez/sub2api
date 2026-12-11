# 个性化模块与源码连续性

在干净上游之上按当前实际 diff 汇总：

| 模块 | 内容 |
| --- | --- |
| runtime | 数据库迁移启动观测、多实例共享并发槽位保护 |
| proxy | Resin 稳定账号身份、代理快照失效、OAuth/请求身份与受信租约恢复 |
| accounts | 账号和日志搜索、筛选 UI、Admin API 权限、手动连接测试与退休字段脱敏 |
| gateway | reasoning、Gemini/Grok 兼容、完整 SSE 帧、终态/错误恢复、取消/首输出期限、鉴权热路径 |
| delivery | 托管缓存、单个 debug 构建、短 HTTP 验证、制品来源与同 digest 原生交付 |

上游实现更好时采用上游，保留尚有价值的定制；不固定模块数量。共享文件按行为拆分。模块提交的维护及推送前核对步骤见 [分支发布](../BRANCH_DEPLOYMENT.md)。

2026-12-09 将零散个性化历史整理为以上五组，基线为上游 v0.2.28 `aa5d53fe81509314f371d53e3b3aa6495ac88b00`。
完整源码 checkpoint `4602f5e1a6bb232d447e5e5b640ea32b9adfaba2` 的 tree `af02cdb8c8c4793b6ce4667acef71fbbb7c4537d` 与已发布 `ec4e446274f53437a9cb05faa4e657951072453b` 完全相同；随后只更新规则和源码对应信息。本次复用已有构建与 HTTP 验证，生产继续如实记录原 SHA/digest。

`deploy/source-lineage.json` 只描述这次同 tree 对应。后续正式更新器从候选完整 SHA 读取它，独立查询 GitHub 的旧生产与 checkpoint tree，并确认 checkpoint 是候选祖先；不接受仅凭声明跳过连续性核验。

纯历史整理不重标已发布制品。验证后的源码与同 digest 制品一起交付。
