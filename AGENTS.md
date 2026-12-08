# 工程约定

更新日期：2026-12-09。

遵循 [StuHelper 根仓工程约定](https://github.com/StuHelper/stuhelper/blob/develop/AGENTS.md)。本模块维护 QQ 群配置、成员、管理动作、消息、举报、订阅、审计与投递记录，独占 `groups` PostgreSQL 18 schema。

## 专属边界与约束

- 代码按 `httpapi/ → 模块根包 Service → postgres/` 单向分层；数据层使用 `pgx/v5` + `sqlc` 与标准迁移工具；资格、群名片披露许可与机器人绑定由宿主通过公开端口注入。
- 机器人外部动作使用持久任务与执行回执，调用超时后先查询实际结果，严禁盲目重发；撤回内容查看严格遵守动态配置的留存期限，禁止记录消息正文日志或新增业务查看审计。
- 管理操作实时校验当前学校、群与操作能力；配额、冷却与留存窗口全部纳入动态配置中心。
- 改接口先改 `contracts/` 下 OpenAPI，执行 `make generate` 生成服务端代码并同步 `@stuhelper/sdk`。

## 本地验证

- 正式检查设置 `GOWORK=off`；使用隔离 PostgreSQL 与模拟机器人运行 `bash scripts/check-with-postgres.sh`，并在 [module.yaml](module.yaml) 的 `scenario_tests` 登记真实测试函数名。
