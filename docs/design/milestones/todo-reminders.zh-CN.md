# 里程碑：待办与提醒，第一步（站内与邮件）

[English](todo-reminders.md) | 简体中文

所有者 2026-11-24 的事项（[decisions-2026-11-24.md](../decisions-2026-11-24.md)，
“Phase 5 addition”）：侧边栏中的待办，通过通知中心提供站内、邮件和手机提醒，日历以后再接入。
本文是**第一步的契约：待办、站内提醒和邮件提醒。**重复在其后实现，也在本文说明。
手机推送、稍后提醒按钮和日历在此预留（数据形状在下文固定），在后续步骤中实现。

它与原生应用的工作（服务器空间的离线副本与双向同步、原生登录、Electron 外壳）并行进行。
第 10 节具体说明两者在哪里相交，以及为什么互不妨碍。

## 1. 待办是什么

**决定：待办是状态数据库中属于某一个人的一行。它可以指向一个页面，但从不写入页面文件。**

| | 内容 | 优点 | 缺点 |
|---|---|---|---|
| A. 页面属性 | 某个类型的页面，在页头（front matter）中有 `due` 和 `remind` 字段 | 在视图、日历和看板中可见；无需新的存储 | 页面是共享的：一位成员的提醒会成为所有成员的提醒，而“提醒谁、何时提醒”是个人的。每次稍后提醒或标记完成都是一次提交，推送到远程并同步到每个离线副本，页头上还会出现合并冲突。类型的状态取值由空间自定（演示数据 日程 文件夹中是 `计划 / 进行中 / 完成`），服务器无法知道“完成”指什么 |
| B. 独立的个人行 | 状态数据库中的 `todos (用户, 可选的空间 + 页面, 时间, …)` | 天然是个人的；没有提交、同步或冲突；一个索引就能找出所有人到期的提醒 | 不会自动跟随页面自身的日期字段（见下文“以后”） |
| C. 页面正文中的清单行（`- [ ]`） | 给一行 Markdown 设提醒 | 写笔记时自然 | 一行在编辑、合并和离线同步之间没有稳定的标识；正文是共享的 |

选择 **B**，规则如下：

- **待办有自己的标题，或指向一个页面，或两者都有。**在侧边栏快速添加“交水电费”，得到一个没有页面的待办。
  在页面上点“提醒我”，得到一个指向该页面的待办（空间 id + 页面 id；页面 id 永不改变，因此移动和改名不影响链接）。
- **每人每页一个待办。**页面在页头显示此人自己的提醒；标记完成后再设新时间，会重新打开同一行。
  两个人可以在同一页面上各有自己的提醒，彼此看不到。
- **每个待办只有一个时间：何时提醒。**时间已过且未完成的待办为已逾期。第一步没有单独的截止日期。
- **“完成”是此人在这一行上的标记。**它不改变页面的 `status` 或其他属性（那是共享内容；以后的做法见第 9 节）。
- **以后，不在第一步：**跟随页面的日期字段（“在 `due` 日期的 9:00 提醒我，日期变了就跟着变”）；
  清单行上的提醒；把待办指派给他人（这是共享行为，需要与提及一起单独设计）。

## 2. 数据形状

一张表，直接写入 `internal/store/schema.sql`（v0：不写迁移；开发和演示数据库重建）。
SQLite 和 PostgreSQL 使用同一份 SQL，遵循该文件的约定：TEXT `COLLATE "C"`、BIGINT Unix 毫秒、随机文本 id。

```sql
-- A person's to-dos (docs/design/milestones/todo-reminders.md). A row belongs to
-- user_id alone. space_id and page_id point at a page (both NULL / '' for a
-- to-do with no page); one row per person and page. title is the person's own
-- text ('' on a page to-do: show the page's title). page_title is the page's
-- title as last read for this person, shown only while they can read the space.
-- remind_at is the reminder's time (NULL: none); next_fire is when the
-- scheduler fires next (NULL: nothing to fire); sort_key orders the open list
-- the same on both databases (remind_at, or 8e15 for "no time"). tz is the IANA
-- zone the time was chosen in. rrule is how it repeats ('': once).
-- channels: 1 in-app (always), 2 email, 4 phone push (reserved). rev counts
-- changes, for clients that edit offline.
CREATE TABLE todos (
  id         TEXT COLLATE "C" PRIMARY KEY,
  user_id    TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  space_id   TEXT COLLATE "C" REFERENCES spaces(id) ON DELETE CASCADE,
  page_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
  title      TEXT COLLATE "C" NOT NULL DEFAULT '',
  page_title TEXT COLLATE "C" NOT NULL DEFAULT '',
  remind_at  BIGINT,
  next_fire  BIGINT,
  sort_key   BIGINT NOT NULL,
  tz         TEXT COLLATE "C" NOT NULL DEFAULT '',
  rrule      TEXT COLLATE "C" NOT NULL DEFAULT '',
  channels   BIGINT NOT NULL DEFAULT 1,
  done_at    BIGINT,
  fired_at   BIGINT,
  lost_at    BIGINT,
  rev        BIGINT NOT NULL DEFAULT 1,
  created    BIGINT NOT NULL,
  updated    BIGINT NOT NULL,
  CHECK ((space_id IS NULL AND page_id = '') OR (space_id IS NOT NULL AND page_id <> ''))
);
-- The scheduler: what is due, in time order (only rows with something to fire).
CREATE INDEX todos_due ON todos(next_fire) WHERE next_fire IS NOT NULL;
-- The person's open list and its count, by keyset (sort_key, id).
CREATE INDEX todos_open ON todos(user_id, sort_key, id) WHERE done_at IS NULL;
-- The person's done list, newest first, and its trimming.
CREATE INDEX todos_done ON todos(user_id, done_at DESC, id) WHERE done_at IS NOT NULL;
-- One row per person and page; also the page header's lookup and the cascade
-- of a deleted space. Rows with no page (space_id NULL) are not constrained.
CREATE UNIQUE INDEX todos_page ON todos(space_id, page_id, user_id);
-- The daily pass: rows whose space the person could no longer read.
CREATE INDEX todos_lost ON todos(lost_at) WHERE lost_at IS NOT NULL;
```

（schema.sql 中的注释保持英文，与该文件其余部分一致。）

为什么是这个形状：

- **`next_fire` 与 `remind_at` 分开。**`remind_at` 是此人选择的时间；`next_fire` 是调度器的工作清单。
  一次性提醒触发后 `next_fire` 为 NULL，该行离开 `todos_due`，因此调度器的索引只含待触发的项，从不含历史。
  重复的待办把 `next_fire` 设为下一次，不动 `remind_at`。
- **用 `sort_key`，而不是 `ORDER BY remind_at`：**SQLite 把 NULL 排在最前，PostgreSQL 排在最后；
  一个 NOT NULL 的键在两者上给出相同的顺序和相同的游标，这是 `schema.sql` 对所有有序列表的要求。
- **限制**（产品固定，代码中的常量）：每人最多 **1,000 个未完成**待办；每人最多保留 **200 个已完成**
  （标记完成时在同一事务中删除超过 200 的最旧者：无每日扫描，无额外索引）；`title` 1 到 200 个字符，单行；
  `page_title` 截断到 200。
- **开销：**每个待办连同索引约 400 字节。10 万人、每人 20 个待办，共 200 万行，约 0.8 GB。
  每次读取都是一个索引上的一个范围；调度器只读到期的行。

**重复**（在第一步之后实现；规则是 Core 的 `client/todos/repeat`，本服务器与手机引擎共用同一份代码，
契约见 Core 的 docs/api.md“Repeats”一节）：

- `rrule` 用一行保存所用到的 RFC 5545 部分：
  `DTSTART=2026-12-22T09:00;FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,FR;UNTIL=2027-06-30`。
  `FREQ` 为 `DAILY`、`WEEKLY`、`MONTHLY` 或 `YEARLY`；`BYDAY` 仅用于每周；`UNTIL` 是一个日期，包含当天。
  `DTSTART` 是首次提醒在 `tz` 中的墙上时间：31 日在短月之后仍是 31 日，推迟某一次也不会移动之后的各次。
  `MOVED=2026-12-26T09:00` 是我们自己加的部分，仅在待办所处的时间不是规则给出的时间时存在：它是该待办所代表的那一次，
  同样以 `tz` 的墙上时间表示。规则从那一次之后继续，因此提前并完成的一次不会再出现。不需要新增列。
  API 以 `repeat` 给出和接收；请求体中的 `rrule` 会被拒绝。
- **完成即进入下一次。**`done: true` 把 `remind_at` 设为规则中晚于现在、晚于当前时间、也晚于 `MOVED` 的第一次，待办保持未完成；
  没有下一次时才标为完成。应用发送的则是勾选时算出的下一次时间，因此几天后才送达的勾选也只完成一次。不为每一次另建一行。
- **未完成时会再次提醒。**认领时在结束本次触发的同一条语句中，把 `next_fire` 设为规则中现在之后（也在 `MOVED` 之后）的下一次，
  因此始终只有一个待触发的时间，从不保存列表；`remind_at` 停留在逾期的那一次。服务器停机期间错过的各次合为一次提醒。
  提醒中写的时间是规则给出的时间，即使恢复备份后服务器把触发时间改到了不再发邮件的时刻。
- **`updated`** 随此人的每次修改而变，进入下一次时也变；触发时不变。结合列表回答中的服务器时间 `asOf`，
  手机和服务器就能判断手机持有的是哪一份列表。

**预留，第一步不建**（各自在以后的步骤中建；形状现在固定，使上面的内容无需改变）：

- **手机推送和 Web Push**：`channels` 的第 4 位，以及一张表
  `push_targets (id, user_id → users ON DELETE CASCADE, kind 'webpush' | 'apns' | 'fcm',
  endpoint, keys（用 internal/secret 加密）, session_id（所属的应用会话或授权；随之结束）, created, last_ok, failures)`，
  索引 `(user_id)`。注册设备属于原生登录的工作；本里程碑只负责向已注册的目标投递。
  预留的路由即 Core 的 docs/api.md 已经提到的：`GET /api/notifications/push`（VAPID 公钥），订阅的 `PUT` / `DELETE`。
- **稍后提醒**：不需要列。它就是一个新的 `remind_at`（和 `next_fire`）。通知的 payload 带有待办 id，
  以后（与推送一起）在通知上加“1 小时后再提醒我”按钮，只需一次 `PATCH`。
- **日历**：待办的 `id` 就是它的 iCalendar `UID`。先做只读订阅（`GET /ical/{secret}.ics`，每人一个可重置的密钥，
  VTODO 和 VALARM），再做双向 CalDAV 或 Google：每个连接的日历用一张表
  `todo_links (todo_id → todos ON DELETE CASCADE, link_id, remote_uid, etag, synced)`。

## 3. 调度器

服务器进程中的一个 goroutine（`internal/todos`），时钟（`Now` 和定时器）由外部注入，测试中使用假时钟。

- **找出到期的。**它睡到最早的 `next_fire`（`SELECT MIN(next_fire)`：在 `todos_due` 上一次查找）。
  一次写入若把 `next_fire` 设得比当前唤醒时间更早，就在内存中唤醒它；不轮询。
  时间都是整分钟（`remindAt` 截断到分钟），所以同一分钟的提醒一起触发；有到期项时调度器每分钟最多唤醒一次，否则完全不唤醒。
- **认领一批。**唤醒后读取最多 200 个到期行（`WHERE next_fire <= now ORDER BY next_fire LIMIT 200`，
  `todos_due` 上的一个范围），以每批最多 50 行的事务处理。对每一行，在一个事务中：
  `UPDATE todos SET next_fire = NULL, fired_at = :now, rev = rev + 1 WHERE id = :id AND next_fire = :seen`
  （比较并设置：两个进程之间，或一次触发与一次编辑之间，只有一方成功）；若确实改了一行，
  就插入通知，以及（需要邮件时）`mail_outbox` 的行。事务提交，则这次触发在数据库中恰好发生一次；
  未提交，则什么都没发生，下次唤醒会再取到它。重复直到没有到期项，批与批之间让出。
- **数据库外至少一次，数据库内幂等。**站内通知在认领的事务中写入，因此从不重复。
  邮件经过 `mail_outbox`（无链接通知的持久路径，所有者 2026-12-08 的答复）：重启后 24 小时内会重新排队，
  但服务器停止时正在交给邮件服务器的那一封除外：它可能已被接受，因此不再重发，邮件不会到达两次。
- **重启。**内存中不保存重启需要的任何东西：启动时调度器读取 `MIN(next_fire)`，
  服务器停机期间到期的项立即按从旧到新触发。迟到超过 **1 小时**的触发只写站内通知，带 `late: true`，不发邮件
  （过时的邮件是噪音）；触发从不因迟到而被丢弃。
- **负载。**调度器尽量少做事，服务器繁忙时退让：
  - 批很小（50 行），每批是一个短事务，不会长时间占用 SQLite 唯一的写者；
  - 邮件队列超过一半（`mail.Stats().Waiting`），或某组织的发件人达到 `MaxPerSender` 时，需要发邮件的行保持到期，
    下次唤醒再试（只有站内通知的行照常进行）；1 小时后按上面的“迟到”规则处理；
  - 存储压力处于临界区间时，只写站内通知。
  它不占用作业运行器的名额：一次触发只是写几行，不是一个作业。
- **时间与时区。**所有时刻都以 UTC 毫秒存储。`tz` 是选择时间时此人浏览器报告的 IANA 时区
  （`Intl.DateTimeFormat().resolvedOptions().timeZone`），用 `time.LoadLocation` 校验；
  服务器内嵌 `time/tzdata`（二进制增加约 450 KB；alpine 镜像没有 zoneinfo，桌面版也需要）。
  一次性提醒是一个时刻，夏令时不会移动它。对于重复提醒，下一次是规则的墙上时间在 `tz` 中的时刻：
  不存在的墙上时间（拨快）在间隙之后的第一分钟触发；出现两次的墙上时间（拨慢）在第一次触发。
  `tz` 也用于在邮件中格式化时间。
- **两个进程。**比较并设置的认领方式在将来备用服务器也运行调度器时（reserved.md §16）依然安全；
  发送邮件仍在发件箱这一处，以后可在那里加入租约检查。

## 4. 投递

触发时，对每个被认领的行（人和空间每批各读一次，各一个 `IN` 查询）：

1. **静默跳过**：账号被停用或删除，或此人已不能读取该空间（与 `GET /api/spaces` 相同的检查：直接成员、组、
   组织成员身份未被暂停、空间未被删除）。失去访问的行设置 `lost_at`（只设一次）；不发送任何东西，也不在任何地方写入标题。
2. **标题。**没有页面的待办：`title`。页面待办：空间已打开时，按页面 id 读其索引（一次索引查找），
   若标题有变则更新 `page_title`；空间未打开时不打开它，使用 `page_title`。已打开的索引中不再有的页面，
   以 `pageGone: true` 报告，不带链接。
3. **站内通知**，类型 `todo`（这个预留的类型得到其产生者“待办调度器”），`ref` 是空间 id（无页面时为 `''`），
   组织为空间所属组织（无页面时为默认组织），payload
   `{"todo": id, "title", "space": name | "", "page": id | "", "at": remindAt, "late"?: true, "pageGone"?: true}`。
   与所有类型一样，通知记录的是生成时的事实，生成时此人有权读取。铃铛每 60 秒的轮询和浏览器通知
   （或外壳的 `notify.show`）像显示其他类型一样显示它。
4. **邮件**，当该行有邮件渠道，**且**设置 `todos.email` 生效，**且**此人的主邮箱已验证：
   - `internal/mail` 中的类型 `todo_reminder`，按此人的语言（`users.lang`）渲染，时间按 `tz` 显示。
     空间所属组织有自己的发件人（`mail.ownSender`）时由其发送，否则由站点发送，沿用现有路由。
   - 同一批中认领的同一人的提醒合并为**一封邮件**，最多列出 10 条（“另有 3 条”）。
   - 每人每小时最多 **20 封提醒邮件**（内存中，使用现有的 `internal/ratelimit`）；超出后只发站内通知。
   - 链接指向页面（`/s/{space}/p/{page}`）或待办列表（`/todos`），使用该组织的公开地址；不带令牌。
     页脚说明为什么发送此邮件，并链接到待办列表，可在那里关闭邮件。一键退订（RFC 8058）需要签名令牌，留待以后。
5. **`todos.email`**：新的分层设置，布尔值，层级为站点和组织，默认 `true`，`Lower: Allow`
   （站点可设默认、限制或锁定；组织在此范围内决定）。读取的是**空间所属组织**的值：
   由组织决定其页面的提醒能否以邮件发出。没有页面的待办和个人主页空间上的待办，遵循站点的值。
   关闭时，行保留其邮件选择（重新开启后再次生效），界面会说明（第 6 节）。

**页面被删除、移动，或失去访问。**

- *移动或改名：*无需处理；链接是页面 id，标题在读取时刷新。
- *被删除*（在回收站中或已彻底删除）：行保留；触发时带 `pageGone`，列表显示“此页面已被删除”。
  恢复页面即恢复链接。此人可自行移除该待办。
- *空间被彻底删除：*行随之删除（`ON DELETE CASCADE`）。
- *失去访问*（被移出空间或其组、在组织中被暂停或移出、空间移到此人不在的地方）：在触发或读取列表时发现，
  设置 `lost_at`。这样的行从不触发，列表中显示时不带页面标题、空间名称或链接（“你已无法打开的页面”），
  只显示此人自己写的 `title`（若有）。恢复访问后清除 `lost_at`。每日任务删除失去访问超过 30 天的行（`todos_lost` 上的范围）。

## 5. API

Core 的 docs/api.md 新增一节“To-dos”，沿用其惯常风格；内容如下。账号模式、已登录、浏览器会话。
单用户模式下每个路由都回答 `404`（与中转站相同：本地引擎还没有待办）。路由只作用于调用者自己，与中转站一样：
不接受用户参数；API 令牌或 OAuth 访问令牌得到 `403 token_scope`，以他人身份查看得到 `403 view_as_read_only`，
带 `PetalBook-Scope` 得到 `400 invalid`。按域名规则由组织单点登录建立的会话，只能看到该组织空间中的待办。

**待办（To-do）**：

```json
{"id": "01JF8Y2K3M", "title": "", "space": {"id": "6FAVM4ZE32", "name": "Home"},
 "page": "01FXPLAN04", "pageTitle": "交水电费", "access": "ok",
 "remindAt": "2026-12-22T01:00:00Z", "tz": "Asia/Shanghai",
 "email": true, "emailAllowed": true, "repeat": null,
 "done": null, "firedAt": null, "rev": 3,
 "created": "2026-12-20T08:00:00Z", "updated": "2026-12-20T08:00:00Z"}
```

没有页面的待办，`space` 和 `page` 为 null。`access` 为 `ok`、`lost`（不含 `space`、`page` 和 `pageTitle`，见第 4 节）
或 `gone`（页面已被删除）。`emailAllowed` 是空间所属组织（无空间时为站点）生效的 `todos.email`。`repeat` 是重复规则（见第 2 节），只提醒一次时为 null。

| 路由 | 请求体 | 回答 |
|---|---|---|
| `GET /api/todos?state=open\|done&cursor=&limit=` | | `{"items": [To-do], "next": "…", "asOf": "…"}`。`open`（默认）：按 `sort_key`，再按 id（逾期和即将到来的按时间，没有时间的排最后）；`done`：最新的在前。`limit` 1 到 100，默认 50。页面标题从已打开空间的索引刷新（每个已打开空间一次查询，查本页的 id）；未打开的空间不打开。 |
| `GET /api/todos/due?before=<RFC 3339>` | | `{"count": n}`：时间早于 `before`（客户端发送其本地今天的结束时刻）的未完成待办，在 `todos_open` 上计数，最多数到 100。网页随铃铛的轮询一起请求。 |
| `POST /api/todos` | `{"title", "id"?, "remindAt"?, "tz"?, "repeat"?, "passed"?, "email"?, "done"?}` | `201 To-do`，没有页面。 |
| `GET /api/spaces/{space}/pages/{id}/todo` | | `{"todo": To-do \| null}`：调用者在该页面上的待办（`todos_page` 上一次查找）。 |
| `PUT /api/spaces/{space}/pages/{id}/todo` | `{"remindAt"?, "tz"?, "repeat"?, "passed"?, "email"?, "title"?, "done"?, "rev"?}` | `200 To-do`，新建或修改（给已完成的设时间会重新打开）。需要该空间的读取权限；页面必须存在。 |
| `DELETE /api/spaces/{space}/pages/{id}/todo` | | `204`。 |
| `PATCH /api/todos/{id}` | `{"title"?, "remindAt"?: … \| null, "tz"?, "repeat"?: … \| null, "passed"?, "email"?, "done"?: bool, "rev"?}` | `200 To-do`。 |
| `DELETE /api/todos/{id}` | | `204`。 |
| `POST /api/todos/email` | `{"email": false}` | `{"changed": n}`：一次修改调用者所有未完成待办的邮件选择。 |

- `remindAt` 为带偏移的 RFC 3339；截断到分钟，必须在一分钟前到五年后之间。与之一起必须给 `tz`。
  `PATCH` 中为 `null` 表示移除提醒及其重复规则（待办保留）。
- `passed: true` 用于恢复先前的状态（“撤销”）：`remindAt` 最早可为五年前，已过去的时间不会触发。
- 给出 `rev` 时必须与该行相等（否则 `409 todo_changed`，并附当前的 To-do）；不给则最后写入者胜出。
  离线编辑的原生客户端会发送它。
- 新提醒采用客户端发送的邮件选择；网页发送此人的偏好 `pb.todos.email`（在 `.petalbook/prefs.yml` 中，默认 `true`：所有者对问题 2 的答复，见第 11 节）。

错误（每个都有两种语言的翻译，由现有测试检查）：

| 代码 | 状态 | 何时 |
|---|---|---|
| `invalid` | 400 | 标题、时间、时区或 `repeat` 不合法，给了 `rrule`，带了范围头 |
| `not_found` | 404 | 不是调用者的、已不存在，或调用者不能读取的空间或页面（三者回答相同） |
| `todo_changed` | 409 | `rev` 不匹配；响应体带当前的 To-do |
| `todos_full` | 409 | 调用者已有 1,000 个未完成待办；`{"limit"}` |
| `rate_limited` | 429 | 一个人每分钟写入超过 120 次 |
| `token_scope`、`view_as_read_only` | 403 | 同上 |

**MCP 和令牌（以后）：**令牌范围 `todos`，工具 `todos_list`、`todo_create`、`todo_update`；记入 5.9。

## 6. 界面（Core 网页）

- **侧边栏**：在“最近”之后加一项“待办”（To-dos），带逾期和今天到期的数量徽标（`GET /api/todos/due`，
  随铃铛每 60 秒的轮询一起请求，仅在窗口处于前台时）。点击打开 `/todos`。
- **`/todos`**：一个列表，包含此人在当前会话可达的所有空间中的待办，每行标注所属空间（见问题 3）。
  分组：已逾期、今天、即将到来、无时间；已完成是末尾一个折叠的分组。“今天”是浏览器的本地日期。
  顶部是输入框“添加待办”和一个时间按钮。一行：复选框、标题、时间、空间；点击标题打开页面。
  `lost` 或 `gone` 的行变灰并说明原因。
- **页面上**：页面头部操作中的“提醒我…”（铃铛图标；手机上在“更多”菜单中）。设置后，在属性下方显示一行：
  “提醒：12 月 22 日 周二 09:00 · 仅你可见”，带“修改”和“移除”。它不是页面的属性，从不写入文件。选择器：
  - 快捷选项：“今天稍后”（3 小时后，取整到整点；18:00 之后隐藏）、“明天 09:00”、“下周一 09:00”，
    以及页面类型中每个有值的 `date` 字段：“{字段标题} 当天 09:00”（日期在选择时读取一次，不跟随变化）；
  - “自定义…”：日期和时间输入（触屏上使用系统的选择器）；
  - “同时发送邮件”，`emailAllowed` 为 false 时隐藏；此时选择器显示：“此组织已关闭邮件提醒。”
    对有权修改 `todos.email` 的人，后面附上指向管理后台中该设置的链接（“可在 设置 → … 中修改”，路径以届时后台为准）。
- **通知文案**（en-US / zh-CN，遵循 docs/design/copy.md；在其术语表中新增“to-do / 待办”和“reminder / 提醒”）：
  - 标题：“Reminder: {title}” / “提醒：{title}”；
  - 正文：“{space} · {time}”；带 `late` 时：“Sent late because the server was unavailable.” /
    “因服务器暂不可用，此提醒延后发送。”；带 `pageGone` 时：“This page was deleted.” / “此页面已被删除。”；
  - 邮件主题与标题相同；正文：标题、空间、按此人时区显示的时间、按钮“Open the page” / “打开页面”，
    以及页脚“You receive this email because you set a reminder in PetalBook. Manage reminders: {link}” /
    “你在 PetalBook 中设置了提醒，因此收到此邮件。管理提醒：{link}”。
- **手机和平板**（375 和 768 宽，以及横屏）：选择器在手机上是底部面板，在较宽屏幕上是弹出框；
  触屏（`pointer: coarse`）上列表行和复选框的点击区域为 44px；时间标签换行到标题下方，而不是撑宽一行；
  页面不横向滚动；日期和时间输入至少 16px（避免 iOS 缩放）。手机上侧边栏项在抽屉中。

## 7. 权限与组织

- **归属：**只属于此人。没有任何管理员路由能列出或读取他人的待办，无论在站点范围还是组织后台中（与中转站相同）。
  组织管理成员身份，不管理个人的待办。
- **个人空间与共享空间：**规则相同；有读取权限即可在页面上设提醒（读者也可能需要被提醒）。
- **组织：**待办不归其空间所属的组织所有；组织只控制其空间的 `todos.email`，以及与其他地方一样经由成员身份的访问。
  空间移到另一个组织时保留其待办；此后适用新组织的 `todos.email`。
- **被停用的账号：**不触发任何提醒（第 4 节）；停用期间到期的触发被丢弃，行保留。删除账号时一并删除。
- **被移出空间：**`lost`（第 4 节）：不触发，不显示标题，除非恢复访问，30 天后清理。

## 8. 测试与拉取请求

**测试**

- *存储层，在 SQLite 和 PostgreSQL 上*（每次提交前运行 `make test-postgres`）：新建、修改、完成、重新打开；
  每人每页一行；两种数据库上顺序和游标相同（有时间和无时间的待办）；1,000 / 200 的限制；
  删除空间和用户时的级联；两个认领者的比较并设置（只有一个成功）；EXPLAIN 测试确认列表、计数、到期扫描和页面查找使用各自的索引
  （如 `db_explain_test.go`）。
- *调度器，使用假时钟：*在该分钟触发，不提前；把时间改早的写入会唤醒它；重启后按时间顺序补发；
  迟到超过 1 小时带 `late` 且不发邮件；邮件队列满时邮件行保持到期而站内行照常；合并为一封邮件；每小时 20 封的上限；
  被停用的账号、失去访问（任何地方都没有标题，设置了 `lost_at`）、被删除的页面（`pageGone`）；
  `todos.email` 在站点关闭、锁定、对某个组织关闭；未验证的邮箱不发送；给定时区并按其渲染时间。
- *API：*每个路由的错误；`token_scope`、以他人身份查看、范围头、只能看到一个组织的单点登录会话；
  调用者不能读取的空间与不存在的空间同样回答 `404`。
- *网页：*在固定时区中按本地日期分组；在固定时区和时钟下计算快捷选项；不允许时选择器隐藏邮件选项；
  `notifyKinds.json` 以及 `todo` 类型和每个新字符串的两种语言；在浏览器面板中检查 375、768 和横屏手机。

**拉取请求**（每边一个，在分支上逐部分审查）：

1. **Core**：docs/api.md 的“To-dos”一节，通知表中 `todo` 一行补全，设置中加入 `todos.email`，copy.md 的术语；
   然后是网页：侧边栏项、`/todos`、页面上的提醒行和选择器、通知文案、模拟数据（日程 文件夹加几条提醒）。
   先合并：它是契约。
2. **Server**：表、`internal/store/todos.go`、`internal/todos`（调度器）、路由、邮件类型、设置、
   每日任务对失去访问行的清理，以及 Core 版本升级。在 Core PR 审查期间按契约开发；在其之后合并。

## 9. 不在第一步

手机推送和 Web Push（`push_targets`）；通知和邮件中的稍后提醒按钮；跟随页面的日期字段；
完成待办时同时把页面自身的状态标为完成；清单行提醒；指派给他人；日历（订阅，然后 CalDAV / Google）；MCP 工具；
一键退订；单用户模式和原生应用本地位置中的提醒（通过外壳，见下文）。

## 10. 与原生应用工作的交汇处

| 交汇处 | 如何互不妨碍 |
|---|---|
| **通知** | 待办的通知是现有表中的一行，使用预留的类型 `todo`。铃铛、`BrowserNotifier` 和外壳的 `notify.show` 无需修改即可显示；桥接（Core docs/design/apps.md §7）不增加调用。手机推送在此预留为 `push_targets` 和渠道第 4 位；设备注册属于原生登录的工作，投递是本工作的后续步骤。 |
| **页头的同步** | 不向页面文件或 `.petalbook/` 写入任何内容，也不产生提交。离线副本、`apply` 路由（apps.md §9.3 C）和逐页合并感觉不到任何差别。唯一的链接是页面 id，它永不改变。 |
| **离线客户端** | 第一步中路由只能在线使用。每个待办带 `rev` 和 `updated`，应用现在可以保存只读副本，以后可以排队离线编辑，并用 `409 todo_changed` 解决冲突；为此不需要改变路由形状。本地位置（无账号）没有服务器待办；通过外壳的本地提醒（预留调用 `notify.schedule`）由原生团队决定。 |
| **原生登录** | 第一步中路由接受浏览器会话；经交接建立的应用会话也算作浏览器会话。不新增授权或受众。 |
| **改动的文件** | Server：`schema.sql`（追加一张新表）、新的 `internal/store/todos.go` 和 `internal/todos`、一个路由文件、`internal/mail/templates.go`（一个类型）、`internal/settings/registry.go`（一个键）、`store.NotifyKinds`（一个产生者字符串）。Core：docs/api.md（新的一节、表中一行）、copy.md、`AppSidebar.tsx`（一项）、新的网页组件、`notify` 文案。不碰 `web/src/lib/shell.ts`、登录、同步或引擎。少量共享的改动（`AppSidebar.tsx`、`notify` 文案）在合并前基于最新的 main 进行。 |

## 11. 所有者的答复（2026-12-21）

本设计的三个问题已于 2026-12-21 得到答复；上文已按答复写成。

1. **支持没有页面的待办：是。**在侧边栏直接输入“交水电费”，得到一个没有页面的待办，仍是同一种行。
2. **新提醒默认发送邮件：开启**（所有者选择了它，而不是建议的“关闭”）。仍是每个提醒单独的开关（“同时发送邮件”）；
   此人上一次的选择会作为偏好 `pb.todos.email`（默认 `true`）保存。邮件仍然只发往已验证的主邮箱，
   且只在分层设置 `todos.email` 允许时发送。
3. **待办列表把所有组织的待办放在一起**，每条标注所属空间；此人属于多个组织时提供按组织筛选。
   被组织单点登录限定在该组织的会话只能看到该组织的待办。
