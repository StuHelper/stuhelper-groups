---
type: guide
status: Accepted
updated: 2026-12-05
---

# Groups 装配指南

## backend

1. 将 groups 作为独立 Go 模块引入，注册 [模块清单](../../module.yaml) 声明的依赖和能力。platform 为必需依赖，profiles、verification、moderation 和 qq-binding 为可选依赖。
2. 使用迁移身份执行 postgres.Schema。给 groups 运行身份授予 groups schema 的 USAGE、表的 SELECT/INSERT/UPDATE/DELETE 和序列 USAGE/SELECT，不授予其他模块数据权限或 DDL 权限。
3. 构造 postgres.Repository 与 groups.Service。Auth 注入 platform admin.Service，PlatformIdentity 注入相同的可信 admin.Identity。全平台黑名单额外检查平台管理员身份。
4. backend 实现 groups.FactsProvider 并注入 Service.Facts，将可信服务身份配置到 Service.FactsPrincipal。groups 只接收自有 Facts 类型；调用 verification、profiles、qq-binding 的代码与凭据留在 backend。
5. 用 HTTP 认证中间件提供 account.Principal，挂载 httpapi.Handler。请求体中的角色、学校或主体声明不能替代认证身份。群的学校创建后不能通过配置迁移。
6. 为自动动作注入 Bot，为举报分析注入可选 Analyzer。Bot 以 Action.ID 幂等执行并查询实际结果，按当前绑定和配置解析群与用户。执行器使用已登记的机器人身份。
7. backend 的共享 relay 监听 groups.OutboxChannel，在启动、重连与通知后调用 PendingOutbox；每 60 秒兜底补读。传入当前退避和人工处理主题，在数据库中排除后再取最多 100 条。
8. 宿主维护投递退避：5 秒起，指数增加至 1 小时，累计 24 小时转人工。每个主题按返回顺序串行消费，失败后停止该批同主题后续事件，其他主题继续。所有消费者持久提交后调用 ConfirmOutbox。
9. groups.action.requested 调用 Execute，groups.action.result 调用 Fanout。verification 与 qq-binding 的资格、绑定事件转为 groups.UpstreamEvent 后调用 Consume(ctx, event)，无需宿主逐群扇出。
10. backend 逐群分页调用 Sweep、Recover、Cleanup 和 CleanupFrequency，保存检查点，每页最多 100 条。宿主启动时和每分钟调度 CleanupIdempotency 及 CleanupOutbox。

Cleanup 删除到期消息，CleanupFrequency 删除过期频率窗口。CleanupIdempotency 每次清理一页已过保留期的收据和批量摘要。CleanupOutbox 默认清理保留满 24 小时、已确认且未挂起的事件。

宿主按原事件 ID 重试人工队列，并对重试入口执行管理授权和审计。Repository.Relay 是独立运行帮助器，使用本地 Failed/Retry 记录，不与共享 relay 同时启用。它最多处理 1000 个排除主题，超限返回 unavailable。

动作状态包括 pending、executing、unknown、succeeded、failed、cancelled。只有 Bot 返回实际成功，动作才成为 succeeded。网络失败保留 unknown，后续先 Lookup；无法确定是否执行时继续保留 unknown。

同群待执行、执行中和结果未知的动作合计上限为 1000。单次外部动作最长 15 秒，执行租约 30 秒。宿主关闭时取消调用，租约恢复后继续查询实际结果。

## 外部依赖接口

profiles 提供获准披露的名片字段与当前阶段，verification 提供目标学校的资格事实，qq-binding 提供当前 QQ 号码核验与 QQ 互联状态，以及指定群的投递地址。backend 调用来源公开接口并将结果转换为 groups 的类型。名片和准入操作所需的事实端口不可用时，返回 `groups_unavailable`。

清单登记 moderation 为可选依赖。举报分析通过宿主注入的 Analyzer 执行，groups 以自身数据校验建议与当前操作授权。群内记录、管理审计、动作和投递归 groups 所有，跨模块读取使用各自的公开端口。

下面是 groups 的消费端接口。定义见 [dependencies.go](../../dependencies.go)。

```go
package groups

import (
    "context"

    "github.com/StuHelper/stuhelper-platform/account"
)

// CardField separates disclosure permission from source availability. Only
// allowed and available fields may enter a group card; absence is not a violation.
type CardField struct {
    Allowed   bool
    Available bool
    Value     string
}

// Facts contains current eligibility, independent QQ bindings and card disclosure decisions.
type Facts struct {
    AccountClosed bool
    StudentKnown  bool
    StageKnown    bool
    OneBotBound   bool
    ConnectBound  bool
    Student       bool
    Alumni        bool
    Temporary     bool
    Fields        map[string]CardField
}

// FactsProvider is owned by groups; backend implements all provider mappings.
// Unknown stages and provider failures must not be turned into valid eligibility.
type FactsProvider interface {
    GroupFacts(ctx context.Context, principal account.Principal, owner, school string) (Facts, error)
}

// BotScope identifies a registered adapter instance. Platform is onebot or
// official; connect is never a bot transport or evidence of a shared QQ identity.
type BotScope struct {
    Platform string
    BotID    string
}

type BotIdentity struct {
    Bot    BotScope
    UserID string
    UnionOpenID string
}

// IdentityResolver is the backend bot bridge's consumer-owned port. The provider
// must check the current service identity, bot scope and binding on every call.
// Errors use groups sentinels (errors.Is); unavailable is never a missing binding.
type IdentityResolver interface {
    ResolveOwner(ctx context.Context, principal account.Principal, identity BotIdentity) (string, error)
    ResolveBotIdentity(ctx context.Context, principal account.Principal, owner string, bot BotScope, groupOpenID string) (BotIdentity, error)
}
```

### verification/profiles：GroupFacts

GroupFacts 的 principal 是 backend 注入的可信服务身份，owner 是 platform account.Key 编码，school 是群当前配置的学校。提供方每次检查服务身份是否有效、是否拥有该学校的资格细分读取权限，以及每个名片字段的披露权限。

verification.Service.Facts 使用 facts.read 检查学校范围。backend 桥接复用这项授权。Profiles 确认账号正在注销或已关闭时返回 AccountClosed，不再读取该账号的其他事实。活跃账号按提供方的披露许可取得获准名片字段。

backend 将 verification 的资格摘要映射到 Facts.StudentKnown 和 Facts.Student，将阶段映射到 Facts.StageKnown、Alumni、Temporary。StageKnown=false 表示没有可用阶段事实，Alumni 和 Temporary 必须同时为 false，不能把未知阶段解释为普通在校生。

StageKnown=true 时，Alumni 表示该学校的当前有效资格属于校友，Temporary 表示临时新生。两个值都为 false 才表示已确认的其他有效阶段。提供方不得根据年份自行推断毕业或资格失效。

Fields 仅接受 school、grade、department、name、student_id、gender、nickname。每个字段分别返回 Allowed、Available 和 Value；被拒绝、缺失或尚未取得的字段不进入群名片，也不计作违规。

Allowed=false 表示当前服务身份和用途不允许披露；Available=false 表示事实尚未取得。两种情况下提供方必须返回空 Value。Allowed 与 Available 同时为 true 时可以返回已知空值；每个值最多 2048 字节。

gender 的可用值为 male、female、unknown，不从姓名等字段推断。nickname 来自获准取得的自由昵称。groups 还会过滤被拒绝或缺失的字段，拒绝未知字段名、非法性别和矛盾的阶段事实。

FactsProvider 为 nil 时返回 ErrUnavailable；返回 StageKnown=false 且 err=nil 是明确的未知事实。提供方故障返回错误，不能返回空的成功结果。要求学生资格的群不会依据未知阶段放行。

### qq-binding：ResolveOwner 与 ResolveBotIdentity

principal 是 backend 注入的可信机器人服务身份。提供方必须每次检查身份、绑定有效状态，以及对 BotScope.Platform 和 BotScope.BotID 的解析权限；这两个方法不对普通浏览器用户直接开放。

ResolveOwner 接受经认证的机器人事件。OneBot 用已核验的 QQ 号码查账号。官方机器人用腾讯 `author.union_openid` 在配置的 QQ 互联应用内查当前绑定。

ResolveBotIdentity 为指定群操作解析投递地址。OneBot 使用经核验的 QQ 号。官方机器人使用已获准群中的 `member_openid`，以当前 QQ 互联绑定修订校验。

backend 分别返回 `OneBotBound` 和 `ConnectBound`。官方机器人群要求 QQ 互联，OneBot 群要求已核验的 QQ 号。群配置可额外要求 QQ 互联。

backend 在每次接收事件与执行动作前重新解析，并检查当前群配置、动作授权与 owner 一致性。解绑后不得沿用旧身份缓存；解析结果不得把 UserID、群号或机器人 ID 当作权限证明。

### 错误语义

桥接适配器将提供方错误映射为以下 groups 错误，调用方使用 errors.Is 判断。未知错误返回 ErrUnavailable；取消与超时保留 context.Canceled、context.DeadlineExceeded。失败不能附带可使用的部分结果。

| 错误 | GroupFacts | 两个身份解析方法 |
| --- | --- | --- |
| ErrInvalid | owner/school 格式无效 | owner、平台、BotID 或 UserID 格式无效 |
| ErrUnauthenticated | 服务身份缺失或失效 | 服务身份缺失或失效 |
| ErrForbidden | 学校或资格细分读取越权 | 未获准访问该机器人实例或命名空间 |
| ErrNotFound | 完成授权后发现 owner 或学校不存在 | 完成授权后发现当前无绑定或绑定已撤销 |
| ErrConflict | 当前公开事实无法得到一致结果 | 存在歧义绑定，不能唯一解析 |
| ErrUnavailable | 依赖故障、未知错误或响应不符合约定 | 依赖故障或无法确认当前绑定状态 |

没有有效学生资格映射为 Facts.StudentKnown=true、Student=false；阶段未知由 GroupFacts 返回 StageKnown=false，均不冒充依赖故障。字段级披露被拒绝通过 Allowed=false 表达；整个资格请求越权返回 ErrForbidden。

### backend 桥接映射

backend 实现上述接口，直接导入私有模块并调用它们的公开 Service 方法。groups 仓库、测试及 CI 不导入或 checkout 私有源码。接口中的 account.Principal 来自公开 platform，桥接按 Issuer、Subject 转换为提供方的主体类型。

| 来源事实 | groups 字段或返回值 | 映射要求 |
| --- | --- | --- |
| profiles 账号状态 | Facts.AccountClosed | 正在处理中或已关闭时为 true |
| qq-binding 绑定状态 | OneBotBound、ConnectBound | 分别使用对应绑定状态 |
| verification.Facts 成功返回的 CampusEligibility | StudentKnown=true、Student=CampusEligibility | 无资格是明确的 false；调用失败返回错误与零值 Facts |
| verification/profiles 当前学校阶段 | StageKnown、Alumni、Temporary | 没有阶段事实时 StageKnown=false；不按年份推断阶段 |
| profiles/verification 字段披露决定 | Fields[name].Allowed | 按服务身份、学校与用途逐字段判断 |
| 已取得的名片字段 | Fields[name].Available、Value | 未许可或尚未取得时 Value 为空；姓名、学号、性别不得自行推断 |
| 当前机器人绑定的 owner | ResolveOwner 的字符串结果 | 唯一匹配指定机器人命名空间，编码为 account.Principal.Key() |
| owner 在指定机器人的当前绑定 | ResolveBotIdentity 的 BotIdentity | Bot 等于请求值，UserID 为该路由需要的投递地址 |

资格和阶段只读取目标学校，字段来自授权后的公开方法。任一实际调用失败时，桥接立即返回零值 Facts 与映射后的错误，不保留已经取得的 QQ 或资格部分结果。明确未知的资格或阶段使用对应的 Known=false 表示。

提供方的 invalid_input、无效主体或标识错误映射 ErrInvalid；未登录或服务身份失效映射 ErrUnauthenticated；范围越权映射 ErrForbidden；授权后对象不存在或绑定已撤销映射 ErrNotFound；歧义绑定或事实冲突映射 ErrConflict。

提供方停用、断连、响应无法验证与其他未知错误映射 ErrUnavailable；context.Canceled 和 context.DeadlineExceeded 保留原错误。桥接按具体提供方错误值使用 errors.Is 匹配，不根据错误文本猜测。面向群业务的 Service 将事实依赖失败统一返回 unavailable。

周期复核保留暂时读不到事实的成员状态，继续处理同页及后续页成员，下一轮从头复核。

groups 的 currentFacts 在资格判断和名片操作前校验自有 Facts，过滤无权披露或未取得的字段，拒绝矛盾阶段与无效字段。它不访问来源模块，也不负责来源 DTO 或错误转换。行为测试只使用本仓库的 FactsProvider 替身。

backend 的机器人执行器还应校验解析返回值与请求实例一致，再调用实际机器人。解析接口是宿主装配约定，groups 不提供身份解析实现；调用方不得用空字符串或零值 BotIdentity 代表解析成功。

事件生产方遵循模块通信规范，传入稳定的 ID、source、subject 和单调 revision。Consume 接受 qq-binding 与 verification 的 CloudEvents 1.0 事件。见[模块通信与一致性](https://github.com/StuHelper/stuhelper/blob/develop/docs/spec/module-protocol.md)。

## outbox 与上游事件

### outbox 读取端口

```go
const OutboxChannel = "groups_outbox"

type OutboxReader interface {
    PendingOutbox(ctx context.Context, limit int, excludeSubjects []string) ([]Event, error)
    ConfirmOutbox(ctx context.Context, id string) error
}
```

postgres.Repository 实现 OutboxReader。limit 必须为 1–100，排除主题最多 1000 项，nil 与空集合等价，重复项允许但计入上限。参数越界返回 groups.ErrInvalid。

PendingOutbox 只读 sent_at IS NULL 的行，在 SQL 中先排除主题，然后按 subject 的字节顺序、revision、事件 ID 升序排序并应用 limit。部分索引限定未确认记录，不在读取后过滤首批。

读取不领取或确认事件；同一批可以包含同主题的多条记录。所有 outbox 事件来源均为 groups，因此上述排序保持每个 (source, subject) 内的顺序。宿主不得在较早事件失败后继续消费或确认同主题后续事件。

ConfirmOutbox 在首次确认时保存时间，重复确认成功且保持原时间，未知 ID 返回 groups.ErrNotFound。它仅供可信 relay 调用，宿主在全部消费者成功提交后确认。

共享 relay 将处于退避或人工处理阶段的主题传入 excludeSubjects。独立 Repository.Relay 从本模块的 Failed 和 Retry 记录取得排除主题。

groups 自有 outbox 仍使用 Event：revision 在封套顶层，traceparent 可选，data 是该事件的业务 JSON。HTTP Traceparent 请求头经校验后透传到 outbox、Execute 与 Fanout。

### owner 反向查询

```go
type ManagedGroup struct {
    ID     string `json:"id"`
    School string `json:"school"`
}

func (s *Service) GroupsForOwner(
    ctx context.Context, owner account.Principal, cursor string, limit int,
) (Page[ManagedGroup], error)
```

owner 的 Issuer、Subject 必须构成有效平台账号键。按完整 owner 键查询，返回 joined=true 且 state 非 removed、同时存在 groups 配置的群。其他用户、已离群、待入群及未由 groups 配置管理的群不返回。

单页 `limit` 为 1 至 100，必须显式传入。结果按群 ID 字节顺序升序。数据库最多读取 `limit+1` 条以判断后续页。有后续页时，`next_cursor` 为最后返回的群 ID。空字符串表示结束。

游标最多包含 128 个 Unicode 码点。超限返回 `groups.ErrInvalid`。

此接口是 backend 专用 Go 端口，没有新增 HTTP 路由。owner 参数标识查询对象，不代表调用者授权。backend 若把结果提供给管理端或信息查询调用者，仍须检查调用者对各群的当前读取范围。

### 上游事件形状

```go
type EligibilityChange struct {
    Owner    string `json:"owner"`
    Revision int64  `json:"revision"`
}

type UpstreamEvent struct {
    SpecVersion     string            `json:"specversion"`
    ID              string            `json:"id"`
    Source          string            `json:"source"`
    Type            string            `json:"type"`
    Subject         string            `json:"subject"`
    TraceParent     string            `json:"traceparent,omitempty"`
    Time            time.Time         `json:"time"`
    DataContentType string            `json:"datacontenttype"`
    SchoolID        string            `json:"schoolid,omitempty"`
    Data            EligibilityChange `json:"data"`
}

func (s *Service) Consume(ctx context.Context, event UpstreamEvent) error
```

```json
{
  "specversion": "1.0",
  "id": "qualification-change-001",
  "source": "verification",
  "type": "verification.credential.revoked.v1",
  "subject": "credential/example-001",
  "time": "2026-11-09T00:00:00Z",
  "datacontenttype": "application/json",
  "schoolid": "school-example",
  "data": { "owner": "dGVzdA:dXNlcg", "revision": 2 }
}
```

此示例 owner 是测试 issuer/subject 的规范编码，data.owner 使用 account.Parse 校验。source 与 subject 均须保留提供方原值：verification 通常以资格对象为主题，qq-binding 的统一绑定变化以 owner 为主题。

以下表格完整列出 groups 接受的类型与类型族。* 表示符合事件类型语法的非空子类型，名称只使用小写字母、数字、点与短横线，版本固定为 v1。表外类型或来源与类型不匹配时返回 ErrInvalid，不写 inbox。

| source | 接受的 type / 类型族 | subject 与修订 |
| --- | --- | --- |
| verification | verification.credential.*.v1 | 原资格对象主题，data.revision 为该主题的正整数修订 |
| verification | verification.teacher.*.v1 | 原教师资格对象主题，data.revision 为该主题的正整数修订 |
| verification | verification.identity.verified.v1 | 保留提供方主题与正整数修订 |
| qq-binding | qq-binding.owner-bindings.changed.v1 | subject=data.owner；id 是 data.revision 的规范十进制字符串 |
| qq-binding | qq-binding.binding.*.v1 | 保留提供方主题与正整数修订 |
| qq-binding | qq-binding.unlink.*.v1 | 保留提供方主题与正整数修订 |
| qq-binding | qq-binding.account.closed.v1 | 保留提供方主题与正整数修订 |

所有类型共用上述 UpstreamEvent 字段：specversion 为 1.0，datacontenttype 为 application/json，time 为非零时间，data.owner 为规范账号键，data.revision 为 JSON 整数，使用 Go int64 表示且必须大于 0。

ID 最多 256 字节，subject 最多 2048 字节，type 最多 128 字节，schoolid 可选且最多 128 字节。封套字符串不得含控制字符。字段名是 data.owner 和 data.revision，不使用 account、version 或字符串形式的 revision。

当前 qq-binding 提供方使用 qq-binding.owner-bindings.changed.v1。依据其提交 49df06ddf58a4521ccb07ff61442e0b5ded6fce2 的 outbox.go 与 postgres/outbox.go，持久 outbox ID 同时作为修订值，不要求同一 owner 的修订连续。

该类型额外校验 subject 等于 data.owner，id 等于 strconv.FormatInt(data.revision, 10)。因此带前导零、正号、非数字或与 revision 不一致的 id 都会被拒绝。schoolid 仍是可选扩展字段，当前提供方不填。

下面是群模块测试使用的合成样例，字段来源见[夹具说明](../../testdata/README.md)。

```json
{
  "specversion": "1.0",
  "id": "42",
  "source": "qq-binding",
  "type": "qq-binding.owner-bindings.changed.v1",
  "subject": "dGVzdA:dXNlcg",
  "time": "2026-11-09T00:00:00Z",
  "datacontenttype": "application/json",
  "data": { "owner": "dGVzdA:dXNlcg", "revision": 42 }
}
```

backend 从 verification.Envelope 或 qq-binding.Envelope 逐字段复制到 UpstreamEvent，保留事件类型、subject、ID、data.owner 和 data.revision。不使用时间戳重新生成修订，也不先把 int64 转成浮点数，避免大 ID 丢失精度。

groups 出站 Event 的 revision 位于顶层，上游输入仍使用 data.revision。两种布局分别映射，不能混用。已因不支持统一绑定变化类型而进入重试的事件可按原封套和原 ID 再次消费。

### 消费事务与 Sweep 分工

Consume 自行反查 owner 的受管群，并包括仍有效的入群申请，让补齐资格后可推进待批准流程。已移出成员与不存在配置的群不处理。schoolid 保留在封套中，实际资格按每个目标群的当前学校配置重新读取。

同一事务完成 inbox、(source, subject) 修订更新、资格状态、审计和 outbox。重复 ID 且内容相同直接成功，内容变化返回 ErrConflict；新 ID 的旧修订或相同修订登记去重后忽略，不再次读取事实。

修订始终按 (source, subject) 比较。verification 的不同资格对象互不合并，qq-binding 的统一绑定变化按各自 owner 主题比较，不能把不同 owner 或不同来源合并成同一修订流。事件定位待重算的对象。groups 按当前 FactsProvider 返回的事实和目标群配置判断准入。没有关联群时也记录 inbox。

事实读取按本次事件的 owner 和学校复用，外部请求在数据库事务外完成。写入前重新检查事件修订、关联群及当前限制。

单事件最多重算 1000 个关联群，事务期限 10 秒。超过上限返回 ErrUnavailable，任何群的依赖失败或事务失败均整体回滚，不留下 inbox、修订、部分状态或待执行动作。宿主保留原事件重试，超限应告警并处理该 owner 的异常规模。

事件路径负责变更后的及时重算。Sweep 继续按群分页、每页最多 100 条，负责时间自然到期、提醒、事件源暂不可用时的周期性核对，并保留已有延期与豁免。Sweep 不读取 outbox，也不代替事件确认。

backend 直接转发上游封套，等待 Consume 成功后确认来源事件。groups 出站动作消费者调用 Execute 或 Fanout。

## Koishi

qq-binding 插件处理私聊绑定码。群服务适配器按以下规则处理群事件和命令。接入和验收状态见[实施状态](../development/implementation.md)。

- 从受信任 session 提取 platform、selfId、guildId、userId、messageId，再由 backend 解析 owner。拒绝伪造的操作者字段和未登记的机器人、群。
- 上报成员申请、加入、消息和撤回事件。后端通过 MemberEvent 确认实际成员状态，通过 Ingest 保存获准留存的消息。未配置留存时不保存正文。
- 机器人入站事件按具体业务对象维护单调修订：消息与撤回使用 `{group}/messages/{id}`（初始消息报 1、撤回报 2），成员进退使用 `{group}/members/{owner}`。撤回通知在留存期内保留原发送者、正文与附件引用。
- 消费后端 Action，执行批准、提醒、欢迎、警告、禁言、解禁、踢出、发送、转发、撤回和名片修改。平台不支持的动作返回明确失败。
- 以 Action.ID 保存执行回执。实现 Lookup，区分已成功、已失败、确定未执行和结果未知。超时不得直接重发处罚或消息。
- 掷骰子与自助禁言使用当前请求人身份调用 Command，客户端不能指定其他人。禁言时长交给平台执行，到期由平台自动结束，管理员可提前解禁。
- 将群管理、信息查询、娱乐功能分别注册菜单。信息查询继续调用对应模块。聊天工作台收到 message.changed 后通过受授权接口读取消息，不能广播正文。
- 各群事件接收目标分别展示动作结果。图片使用受授权的媒体标识，媒体代理必须检查当前群权限与留存期限；本模块不生成公开图片 URL。

## 接口使用

[OpenAPI](../../contracts/groups.openapi.json) 定义 HTTP 路由和请求类型。SDK 的 server 参数填写服务根地址。以下路径中的 `{group}` 是内部群 ID。

| 方法与路径 | 请求 / 响应 | 用途 |
| --- | --- | --- |
| GET /api/v1/groups | GroupSummaryPage | 群摘要与计数 |
| GET /api/v1/groups/directory | DirectoryGroupPage | 学生端公开群目录发现 |
| GET /api/v1/groups/me | MyGroupPage | 本人的群、申请与下一步动作 |
| GET /api/v1/groups/{group} | GroupConfig | 当前配置与 revision |
| PUT /api/v1/groups/{group} | GroupConfigInput / GroupConfig | 创建或更新配置 |
| GET /api/v1/groups/{group}/members | MemberPage | 成员与资格处理阶段 |
| GET /api/v1/groups/{group}/actions | ActionPage | 动作与实际执行结果 |
| GET /api/v1/groups/{group}/reports | ReportPage | 举报与分析结果 |
| GET /api/v1/groups/{group}/hits | HitPage | 规则命中 |
| GET /api/v1/groups/{group}/messages | MessagePage | 获准留存的消息 |
| GET /api/v1/groups/{group}/subscriptions | SubscriptionPage | 事件订阅 |
| GET /api/v1/groups/{group}/blacklist | BlacklistPage | 群黑名单 |
| GET /api/v1/groups/{group}/warnings | WarningsPage | 警告累计 |
| GET /api/v1/groups/{group}/watch | WatchPage | 观察名单 |
| GET /api/v1/groups/{group}/deliveries | DeliveryPage | 各接收目标的动作结果 |
| GET /api/v1/groups/{group}/audit | AuditPage | 群级管理操作审计（不含消息正文） |
| GET /api/v1/groups/{group}/progress | Member | 本人申请进度 |
| GET /api/v1/groups/{group}/actions/{action} | Action | 当前机器人动作状态 |
| POST /api/v1/groups/{group}/commands | Command / Result | 管理或用户命令 |
| POST /api/v1/groups/{group}/batch | Bulk / BulkResult | 批量预览与逐项执行 |
| POST /api/v1/groups/blacklists | BlacklistInput / Result | 单群、多群及全平台黑名单 |

### Web：我的群与入群进度

GET /api/v1/groups/me 只使用认证中间件给出的 account.Principal，不接受 owner、issuer、subject 或管理角色参数。普通登录用户无需 groups.read 管理权限。未登录返回 401 groups_unauthenticated。

每项返回 id、name、school、掩码 number、joined、state、deadline、requires_password、eligibility、missing_conditions、unknown_conditions、next_actions。没有其他成员、群管理计数、配置、口令摘要、名片资料或处置原因。

joined 表示已由机器人确认加入，state 是本人当前处理阶段。待入群申请也列出，removed 记录和没有 groups 配置的群不返回。deadline 为 UTC date-time；没有期限时返回 null，GET 不修改期限或处理状态。

此接口复用 GroupsForOwner 的关联索引，额外包含有效申请。先读取本人记录和公开群信息，再在事务外按账号和学校读取事实。返回前在新的只读事务中复核记录和资格变化代数。

`limit` 默认 50，范围 1 至 100。使用服务端返回的 `next_cursor` 继续按群 ID 字节顺序升序读取，空字符串表示结束。「我的群」与群目录的游标均最多包含 128 个 Unicode 码点。未知查询参数或无效分页返回 400 `groups_invalid_request`。

eligibility 为 eligible、ineligible 或 unknown，只说明当前准入条件是否满足，不表示已经批准入群，也不会撤销既有豁免。所需事实明确未知时返回 unknown，不能视为具备资格；不需要的学生资格条件不参与判断。

| missing_conditions | 含义与 next_actions |
| --- | --- |
| qq_onebot | 目标群经 OneBot 管理，bind_qq_onebot |
| qq_connect | 群设置要求 QQ 互联，bind_qq_connect |
| student_verification | 已确认缺少学生资格，verify_student |
| alumni_not_accepted | 当前群不接受校友，contact_group_admin |
| temporary_not_accepted | 当前群不接受临时新生，contact_group_admin |
| password | 本人尚未通过当前口令要求，submit_password；管理员尚未设置口令时为 contact_group_admin |
| restricted | 存在有效准入限制，contact_group_admin，不返回管理原因 |

unknown_conditions 包括 bot_channel、student_eligibility 和 student_stage，next_actions 提示 refresh。学籍阶段只在已有有效学生资格时参与判断；已确认没有学生资格时直接引导认证，不要求用户重复认证已有有效资格。

requires_password 表示群采用口令模式，即使本人已经通过口令也保持 true；是否仍需提交由 missing_conditions 中的 password 表示。通过口令不会自动授予学生资格。

next_actions 是 Web 动作类别，不是权限令牌。前端按下一步动作打开对应 QQ 绑定、学生认证、动态口令或联系入口，也可刷新。条件已满足但仍待加入或状态尚待更新时，也提示 refresh。

需要读取当前事实时，FactsProvider 缺失、实际依赖调用失败或事实格式矛盾，返回 503 groups_unavailable，不返回已经计算的部分页面。提供方应明确区分绑定缺失和依赖查询失败。

此接口复用入群与执行前检查的资格判定，只读取数据，不执行入群批准、提醒、移出，不写业务查看审计、inbox 或 outbox。实际状态推进仍由 Consume、Sweep 和机器人回执负责。确认账号注销时将本人关系终止为 removed，并清除活动准入记录。可信宿主可以调用 ContainsMember 核对指定学校和群的当前已确认成员关系。

SDK 使用 listMyGroups 和 listGroupDirectory 读取本人群列表及公开目录。me 与 directory 为保留路径，新配置不能使用这两个群 ID。

GET /api/v1/groups/directory 支持按 school、category、cursor、limit 查询 discoverable=true 的群公开卡片，包含分类、简介、准入摘要、口令提示与本人状态，不暴露完整群号或管理计数。

要求学生资格的群只向当前具备该校校园资格的人展示。单群黑名单过滤对应群，平台黑名单返回禁止访问。数据库先筛选可见群，再按群 ID 分页。有后续可见群时，游标取当前页最后一个可见群的 ID。

`student_stage_status` 表示本人学生阶段与群规则的匹配结果。校友和临时新生限制、阶段待确认均在卡片中单独标出，用户仍可浏览群规则。

### 群摘要与列表

GroupSummary 包含 id、school、name、number、member_count、bot_enabled、require_student、pending_count、revision。number 只显示群号末四位，其余位为星号；未登记群号时为空字符串。

member_count 统计 joined=true 的成员。pending_count 是待处理资格记录数与 pending/executing/unknown 动作数之和，同一成员可能同时贡献两项。revision 是配置修订号，成员与动作变化不递增配置修订号。

所有列表返回明确类型的 items 与 next_cursor，limit 默认 50，范围 1–100，未知查询参数返回 400。默认按记录 ID 的字节顺序升序排列；actions、reports、hits、messages 支持 order=desc 按 (created_at, id) 组合游标倒序分页。

members 支持按 state、joined、exempt 筛选，actions 支持按 state、kind 筛选，reports 支持按 state 筛选，messages 支持按 recalled 筛选。读取每页时重新检查权限与留存期限。

用户在群成员、管理动作、举报、命中和名单中的显示名来自当前有效的公开资料。系统先核对当前群的读取权限，再批量查找显示名。

管理群列表支持按名称或掩码群号搜索。每页校验匹配群的当前读取权限。

成员 ID 对应 owner，其他 ID 为记录键。Report 记录 created、updated、结案操作者 resolved_by，并在留存有效时记录被举报消息作者 target（不含消息正文）；Hit、Blacklist、Watch 与 Message 持久化 UTC 时间戳。

Member 中尚未设置的 deadline、reminder、last_play、muted_until 使用 0001-01-01T00:00:00Z。Action.lease_until 只在 executing 时存在，result 保存实际结果码或 lookup_required，不承载租约时间。

### 配置并发与口令

PUT 使用 GroupConfigInput，expected_revision 必填。首次创建传 0，后续传当前配置 revision。服务端在同一事务中比较并递增 revision，过期更新返回 HTTP 409、groups_conflict，不写配置、审计或 outbox。

同一幂等键在首次写入后 24 小时内可重放相同请求，即使当前修订已推进。键相同但内容不同返回 groups_conflict。期限届满后按新请求处理。批量结果按整批首次写入时间过期，更新时仍校验当前权限。

PUT 省略 password 时保留口令和代数。传入非空口令或空字符串时递增 password_epoch。已完成准入的成员保留口令资格。未入群的申请者需按最新代数重新提交口令。数据库迁移补记以前已确认入群且处于 restored 状态的准入记录，并用原插入时间规范旧批量摘要。

card_preview 支持在不触发提醒或自动改名片动作的前提下只读预览目标成员预期名片（可通过 text 传入候选模板）并返回 missing_fields。MyGroup 在启用名片检查且缺少模板所需许可字段时返回 missing_card_fields 字段键提示，不携带任何字段值。

number 在 PUT 中可选，传入 5–20 位数字时保存掩码后的显示值；省略保留当前掩码。机器人路由仍按 backend 的内部群 ID 映射，不能用显示群号决定目标。

### 命令与错误

Command 是以 kind 为判别字段的 oneOf，每个分支禁止无关字段并列出必填字段。mute 必须提供 target、seconds；send 必须提供 text；subscribe 必须提供 receiver、enabled，false 也是有效输入。

apply、password、dice、self_mute、report 属于用户命令，从认证身份取得操作者，不接受 target。其余命令按当前群与操作能力授权。发送消息、提交举报、提供举报反馈等命令接收业务正文。

警告、禁言、踢出、黑名单、延期、豁免、观察和动作取消等管理命令直接提交目标和必要的操作参数。系统随操作记录管理员、时间、群、目标与结果。黑名单秒数为 0 时永久生效，群内命令省略秒数也是永久。

批量命令使用 BatchCommand，支持 warn、mute、unmute、kick、recheck、extend、exempt、unexempt、card。targets 按顺序提供 1 至 100 个不同目标。预览在同一只读事务中检查权限并计算各目标结果，提交时按当前状态重新判断。

批量警告、禁言、解禁和踢出只对当前已入群的成员排队。缺少成员记录时返回 `not_found`，未入群或已移出时返回 `not_joined`。这些目标不创建动作、执行审计或投递事件，其他有效目标继续处理。

响应保留全部目标的 `items`。`executed` 和 `skipped` 各自按输入顺序排列，空清单返回 `[]`。预览中 `executed` 列出预计会处理的项目。提交后 `pending` 表示已排队，调用方可用动作 ID 查询机器人结果。

`skipped` 每项包含 `target`、稳定原因码 `reason_code` 和中文说明 `reason`。机器人关闭、队列已满、无需撤销豁免等情况也在此列出。相同幂等键和请求可在收据保留期内取回原结果，基础设施故障后重试会接续尚未完成的目标。

extend 以当前时间与既有截止时间的较大值为基准顺延秒数，不会缩短剩余宽限期。unexempt 撤销成员豁免后立即按当前真实资格重算，转入 restored、awaiting_verification 或新的 grace 宽限期并记录审计。

Problem.code 是固定枚举，可选携带脱敏子码 reason、关联字段名 field 与冷却秒数 retry_after_seconds（个人冷却时同步返回 HTTP Retry-After 头）。Result 可选返回 max_value、seconds、pity_remaining，供多语言客户端与机器人按翻译键参数化渲染骰子面数、禁言时长和保底剩余次数。

HTTP 422 表示请求不符合分支字段要求或功能未启用，分别使用 groups_unprocessable、groups_disabled。HTTP 503 使用 groups_unavailable，表示依赖不可用或返回事实无法验证。错误响应不返回内部异常文本。

### BJ1 群归档运行策略

管理接口 `/api/v1/groups/operations/archive-settings` 使用全平台 `groups.configure` 权限。读取返回当前修订号。保存需提交原修订号和幂等键。系统在同一事务写入策略、操作审计和修订事件。

自动入白需选择通道和截止时间，只对启用时收到的机器人加入事件生效。已加白记录与人工移白按原流程处理。归档留存支持 1 至 365 天，设置为空时暂停清理。

BJ1 使用专用凭据读取策略并确认已接收的修订。后台同时返回保存的修订和最近一次确认。首次未发布、读取失败或版本失序时暂停自动入白与清理，获准群继续归档。部署私有文件维护初始名单、机器人、连接与凭据。

### 数据升级

迁移使用独立迁移身份。升级前写入的机器人 inbox 摘要继续使用原始封套和业务载荷校验。同一事件重放时沿用旧收据，修订号按消息或成员独立推进。
