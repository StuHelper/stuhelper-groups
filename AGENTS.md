# 工程约定

更新日期：2026-12-09。

遵循 [StuHelper 根仓工程约定](https://github.com/StuHelper/stuhelper/blob/develop/AGENTS.md)。本模块维护校园 QQ 群配置、成员记录、管理动作、消息归档、举报、订阅、审计与投递状态，独占 `groups` PostgreSQL 18 schema。

## 职责与技术约束

- 代码按 `httpapi/ → 根包 Service → postgres/` 单向调用；数据层使用 `pgx/v5` + `sqlc` 与统一迁移工具；校园资格、群名片公开许可和机器人绑定通过宿主注入的公开接口查询。
- 机器人外部调用使用持久化任务与执行回执，请求超时后先查询实际执行结果，禁止盲目重发；查看撤回消息须校验后台配置的保留窗口，不把消息正文打进运行日志，也不额外记录普通查看审计。
- 管理操作每次实时校验学校、群与管理员权限；各类配额、冷却时间和保留窗口统一在后台配置中心维护。
- 修改接口时先改 `contracts/` 下的 OpenAPI 文件，执行 `make generate` 生成服务端代码并同步更新 `@stuhelper/sdk`。

## 本地验证

- 正式检查设置 `GOWORK=off`；使用隔离 PostgreSQL 与模拟机器人运行 `bash scripts/check-with-postgres.sh`，并在 [module.yaml](module.yaml) 的 `scenario_tests` 登记真实测试函数名。
