# PetalBook

[English](README.md) | 简体中文

自托管的个人写作与笔记应用：内容是 Git 仓库里的 Markdown 文件，通过网页
所见即所得地编辑，不需要懂 Markdown。

**状态：早期开发中。** 第 1 期（自己能日用）的功能都已做完：账号和空间、
跟随远端 Git 仓库、草稿与版本历史、图片附件、卡片视图、快速记录、三种编辑
模式、Markdown 导入、中英文界面。还没有经过长时间的实际使用。

## 运行

**一个程序（含网页端）。** 需要 Go 和 Node.js，第一次还需要联网：
网页端属于 [PetalBook-Core](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/README.zh-CN.md)，`make release`
从 `go.mod` 固定的 Core 版本的源码构建它。

```bash
make release
```

```bash
./petalbook serve --space ~/notes
```

然后打开 http://127.0.0.1:8080 。网页端已嵌入程序，单用户模式只监听本机。
没有 Node.js 时 `make build` 只编译 API，此时 `/` 会提示网页端未内置。

多用户模式用 `--data` 代替 `--space`：第一次启动时日志里会给出创建管理员的链接，
没人能登录时可以用 `petalbook user add|passwd|list` 直接改数据目录。状态库默认是
SQLite，设置 `PETALBOOK_DATABASE` 可以换成 PostgreSQL。`petalbook serve --help`
列出全部选项（每个选项也可以用 `PETALBOOK_` 加大写选项名的环境变量设置）。

```bash
./petalbook serve --data ~/petalbook-data --public-url https://notes.example.com
```

**第一次启动的预设。** `--profile cn` 只在状态库为空（第一次启动）时写入一组更严格的站点默认值：
对外共享（API 令牌、MCP 等让内容离开组织的功能）默认关闭，GitHub 保持开启（国内可访问，只是慢）。
这些只是普通的站点默认值，管理员之后可以逐项修改；之后不能切换预设，状态库已建好时同样的 `--profile` 只记一行日志，不同的会被拒绝。

```bash
./petalbook serve --data ~/petalbook-data --public-url https://notes.example.com --profile cn
```

**PostgreSQL。** 给 PetalBook 单独建一个库，用内置的 `C.UTF-8` 区域（PostgreSQL 17 起），
这样排序和大小写都不随操作系统的区域走，和 SQLite 一致；库的区域不是 C 时启动日志会警告
（表里的文本列都声明了 `COLLATE "C"`，数据照样对，但别的地方会受区域影响）。

```sql
CREATE DATABASE petalbook OWNER petalbook TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8';
```

```bash
PETALBOOK_DATABASE='postgres://petalbook:…@db.example.com/petalbook' ./petalbook serve --data ~/petalbook-data
```

（PostgreSQL 16 及更早：`CREATE DATABASE petalbook TEMPLATE template0 ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C.UTF-8'`，
或 `LOCALE 'C'`。）

正式发布之前，状态库的结构只有一个基线（`internal/store/schema.sql`），改动直接改它，不写迁移；
库里记着它是哪个基线建的，用别的基线建的开发库、演示库启动时会被拒绝，要删掉重建。

**更新版本。** 从第一个正式版本起，新版本在启动时先升级旧版本的状态库，完成之后才开始服务；
更新服务器就是停掉旧版本，再用同一份数据启动新版本。升级要么全部完成，要么完全不做：无论因为什么中断，数据库都保持原样。
日志会写明正在升级、从哪个结构版本到哪个版本，以及副本在哪里。

- *更新之前：* 用正在运行的版本做一份备份（`petalbook backup create`，见下）。备份里还有空间和文件，
  恢复它就能回到那一刻。先停掉旧服务器；使用 PostgreSQL 时，也要停掉其他使用这个数据库的服务器。
- *副本：* 服务器先把升级前的数据库写到数据目录的 `before-upgrade/schema-N.db.gz`（单用户模式下在状态目录里），7 天后删除。
  它是压缩过的 SQLite 文件，使用 PostgreSQL 时也一样。升级期间磁盘上要有大约两倍于数据库大小、再加 64 MB 的空间，留下的副本则小得多。
  PostgreSQL 会压缩较长的文本，所以按未压缩的大小计算，可能是 PostgreSQL 所报大小的几倍。
  空间不够时服务器不会启动，会说明需要多少，并且什么都没有改动。`--upgrade-copy=false` 不做副本。
- *退回旧版本：* 旧版本会拒绝已经升级的数据库。停掉服务器，删除 `petalbook.db`、`petalbook.db-wal` 和 `petalbook.db-shm`，
  用运行服务器的用户在数据目录里执行 `gunzip -c before-upgrade/schema-N.db.gz > petalbook.db`，再启动旧版本
  （单用户模式下是状态目录里的 `state.db`）。使用 PostgreSQL 时做法相同，启动旧版本时不带 `--database`；要回到 PostgreSQL，请给它做一份备份，再恢复到一个空的数据库。
  升级之后写入数据库的内容（草稿、账号、设置）会丢失；已保存的页面在各空间的仓库里。
  服务器磁盘上的附件不在副本里：升级之后上传或迁移到磁盘上的文件仍在磁盘上，但数据库里没有它们的记录；
  升级之后附件迁离磁盘的空间，则会到磁盘上寻找已经不在那里的文件。请运行 `petalbook attachments check`（见下），它会列出这两种情况；
  也可以改为恢复升级之前制作的完整备份。

和服务器同时使用的命令（`user`、`token`、`draft`、`security reset`、`backup`）不会升级数据库：请先启动新版本的服务器。

**容器镜像。** 镜像里有 `git` 和 `ssh`，以非 root 用户运行，数据放在卷 `/data`，
默认命令是 `petalbook serve --data /data --listen :8080`（多用户模式）。
`--public-url` 是人们在浏览器里打开的地址，必须给（可以用环境变量 `PETALBOOK_PUBLIC_URL`），
否则浏览器的请求会被当作跨站请求拒绝；放在 https 反向代理后面时写代理的地址。

```bash
docker build -t petalbook .
```

```bash
docker run -d --name petalbook -p 8080:8080 -v petalbook-data:/data \
  -e PETALBOOK_PUBLIC_URL=https://notes.example.com petalbook
```

换命令时把参数写在镜像名后面，比如 `docker run --rm -v petalbook-data:/data petalbook user list --data /data`；
要把宿主机目录挂到 `/data`，用 `--user` 指定能写它的用户。发布版本的二进制和镜像由 `v*` 标签触发
（`.github/workflows/release.yml`）。

**手机应用。** 只有服务器指明了某个应用，它才能在这台服务器上通过提供方（Google、GitHub、组织的单点登录）
或通行密钥登录。团队 ID 和 bundle ID 取自 Apple 开发者账户；包名和签名证书的 SHA-256 指纹取自 Android 构建或应用商店的控制台：

```bash
./petalbook serve --data ~/petalbook-data --public-url https://notes.example.com \
  --apple-app-id <TEAMID.bundle.id> --android-app <包名>:<sha256>[,<sha256>]
```

`--android-app` 可以重复；对应的环境变量是 `PETALBOOK_APPLE_APP_ID` 和 `PETALBOOK_ANDROID_APP`。
地址必须是 https，并且能从互联网访问，因为 Apple 和 Google 要从它的 `/.well-known/` 读取文件。

**给应用的界面更新。** 只有应用所连接的那台服务器需要设置；不设置时，`/app/ui/`
会说明没有可提供的更新。文件在另一台机器上用 Core 的 `scripts/interface` 制作并签名
（[步骤](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/CONTRIBUTING.zh-CN.md#应用界面的更新)）；
私钥和发布记录都不放到服务器上。

```bash
./petalbook serve --data ~/petalbook-data --public-url https://notes.example.com \
  --interface-dir /srv/petalbook-interfaces --interface-key <公钥> --interface-reserve-key <备用公钥>
```

文件夹里是 `ios.list` 和 `ios/<版本>.zip`（`android`、`desktop` 相同），服务器只需要读取权限。
先上传安装包，最后上传清单，每个文件都先用别的名字上传，再改名。服务器在启动时检查这个文件夹，
之后每 15 秒检查一次，不需要重启：签名是否正确、清单是否比见过的最新一份有效清单旧、每个安装包的大小和哈希值是否一致。
错误、不完整或较旧的清单不会提供，日志会写明原因（`interface updates are not offered`）；
在服务器运行期间，只要安装包还在，就继续提供之前的清单。重启之后只看文件夹里的清单。
新清单的安装包不全时，停止提供，直到补全为止；即使放回旧清单，也不会再提供。要撤回一个界面，请签一份不含它的新清单；要立即停止，删除 `ios.list`。
应用已经在使用的界面，只能由版本更高的界面替换。

**一个数据目录只能有一个进程。** `serve` 在运行期间锁住数据目录
（单用户模式下是空间的 `.git` 目录），第二个进程最多等 `--lock-wait`（默认 60 秒），然后带着提示退出；
进程退出或崩溃时系统自动释放锁。滚动重启时，新进程会等旧进程停下，这几秒里请求得到 503，
容器编排里让旧容器先停再启新的（`docker run` 同一个卷时不要两个同时跑）。使用 PostgreSQL 时状态库是共享的，
但空间仍在数据目录里，所以锁仍然是每个数据目录一个。不支持两台服务器共用一个状态库，PostgreSQL 也一样。`user`、`security reset`、`token`、`draft` 只读写状态库，
设计上就是和服务器同时用，不加这把锁；`backup create`（见下）也不加，除非用 `--offline`。

**备份与恢复。** `petalbook backup create --data DIR -o site.zip` 在服务器运行时，把整个账号模式数据目录备份成一个 ZIP。
里面有状态库的每张表（逻辑导出，在同一个快照里读出）、服务器的密钥、本机上有克隆的每个空间的 Git 仓库
（回收站里的项目也一样）、每个已转存空间的索引、保存在服务器磁盘上的附件
（`attachments/`，包括清理时移除、仍可恢复的附件；共用同一文件的只存一份），以及属于人们数据的普通文件：头像、投递区、被举报页面的图片、反馈截图、SSH 主机密钥。
邀请、词语过滤、屏蔽、举报和公告都在数据库里，所以也在备份里。
可以重建或重新获取的不放进去：工作树和索引、已发布页面、做好的导出、附件和每日一句的缓存、
设备提前传来的附件，以及 `ip-places/`（其中自备的文件请自行留存一份）。`--interface-dir` 的文件夹在数据目录之外，也不在备份里。
每张表和每个文件夹的取舍都列在 `internal/backup/decisions.go`。只存在于远程的空间
（已归档，或已转存且索引也没了），以及附件仓库和存储桶里的内容，数据库里记着它们的位置，但备份不复制：
远程丢了，备份救不回这些内容。`create` 先在最终名字旁边写文件，写完整才挪到位（出错或被中断后什么都不留）；
`-o -` 写到标准输出，`-o` 给目录时会在里面按时间命名，`--overwrite` 替换已有文件。它以最低优先级运行并在块之间歇息
（`--fast` 关掉歇息）。

一致性是这样的：先在一个快照里读数据库，再读仓库（历史只增不减，所以数据库里提到的每个提交都在副本里）。
一个空间恢复到被复制那一刻的最后一次提交；还没提交的改动（连续输入时最多 `--commit-max`，10 分钟）不在里面，
而草稿在数据库里，所以在。`--offline` 改为拿数据目录的锁，所以服务器运行时会失败，并拒绝崩溃后留有未提交改动的空间
（先在这个目录上启动一次服务器再停掉）。摘要会列出当时还有改动没提交的空间。
备份期间被删除、恢复、转存或重新获取的空间，会到它的新位置去找。

服务器磁盘上的附件，以快照中数据库的记录为准：之后添加的附件不在备份里，而备份期间保存的页面可能会引用它。
从快照之前到附件复制完为止，服务器不会删除任何附件文件；附件先于仓库复制。这时开始的另一个备份会等待，让删除有机会进行。
每个文件都会与记录中的大小和 SHA-256 比对：缺少或不一致的文件会被列出，其余照常备份，这份备份算不完整（见下）。
不一致的文件按当时的内容保留，并照原样恢复。

**检查磁盘上的附件。** `petalbook attachments check --data DIR` 把 `attachments/` 里的文件和数据库对照：
每个附件（包括清理时移除、仍可恢复的）都应有大小正确的文件，目录里的每个文件也都应在数据库里有记录。
`--read` 另外核对每个文件的 SHA-256，`--space ID` 只查一个空间，`--json` 输出一个 JSON 对象，`--database` 与其他命令相同。
没有记录的文件会连同它的 SHA-256 一起列出。任何附件和记录都不会被改动，服务器运行时也可以执行：看起来有问题的地方会再看一遍才报告。
退出码 0 表示没有问题，3 表示发现了问题，1 表示没能检查（磁盘没有挂载，或目录属于另一个数据库）
或没能检查完整：读不了的空间文件夹会被列出，其余照常检查。这时加了 `--json` 也会输出该对象，其中带 `error`。
站点管理员可以在 `GET /api/admin/storage/attachments` 看到数量、提供文件时发现缺失的附件，以及是否有删除在等待。

**一个空间损坏，不影响其他空间。** 丢失的对象，或断电后变成空文件的内容，会在做备份时查出来
（对每个仓库运行 `git fsck`；`--no-fsck` 跳过）：能读出的部分仍会放进文件，这份备份算不完整。
恢复时会尽量还原这样的空间，不会把丢失的页面当作已删除，并在最后列出它。缺少或损坏的内容，
`create`、`verify` 和 `restore` 都会写到标准错误，加 `--quiet` 也一样，并有单独的退出码：
0 表示完整，3 表示已完成但不完整，1 表示失败（对 `verify` 来说是无效）。定时备份请对 3 发出提醒。

**备份文件里有密钥**，敏感程度等同数据目录，文件权限是 0600。它没有加密；离开本机前请先加密，
比如 `petalbook backup create --data DIR -o - | age -r KEY > site.zip.age`。来自 `PETALBOOK_SECRET_KEY` 的密钥不在文件里，
恢复时要设成同一个值。

`petalbook backup verify site.zip` 不解包就检查文件（每个条目的 SHA-256、每张表的行数、每个引用指向的对象是否在文件里，
以及附件与数据库记录是否双向一致），
无效时退出码为 1。它还会说明这个版本能否恢复该备份：旧版本的备份在恢复时会升级其中的数据库；
更新的版本制作的备份会被拒绝，数据库结构不同的开发版本制作的备份也一样（请使用制作该备份的版本）。它不检查这些引用背后的历史，`create` 和 `restore` 会检查。`petalbook backup restore site.zip --data NEW_DIR` 在最终位置旁边建好目录，完整后才挪过去：
目录必须不存在或为空，数据库必须是新的——SQLite 文件（默认 `NEW_DIR/petalbook.db`）或用 `--database` 给出的空 PostgreSQL 库。
数据库的种类不必和备份时一样：SQLite 的备份可以恢复到 PostgreSQL，反过来也行。密钥与备份记录的指纹不符时会拒绝（`--ignore-key` 仍然恢复）。
数据库装载完、所有内容都写到磁盘之前，目录里会留着 `.petalbook-restoring` 文件，`serve` 拒绝在那里启动；恢复命令最后会删掉它。
要恢复到几分钟之内，仍然靠 PostgreSQL 自己的持续归档（WAL）；这个备份用来每天往机器外存一份。

**恢复之后，服务器不会自行对外做任何事**，直到管理员放行。人们可以登录和工作，他们自己做的事照常进行
（包括邮件验证码和保存后的推送）。等待放行的有：邮件队列里的邮件、条款变更通知、提醒、自动保存搁置的草稿、与远程的同步、
发布到 GitHub Pages、恢复之前的任务（包括仓库迁移）、服务器磁盘和对象存储里的附件删除、回收站清理、到期的账号删除，以及域名复查。
目前没有服务器会自动发送定时公告。这个状态在重启后仍然有效，每次启动时日志都会写明。

随备份而来的 GitHub、GitLab 和 Gitea 连接，会用到访问令牌到期为止（几小时），放行之前不续期：
续期会让原来那台服务器上的连接失效。到期之后，需要这些连接的操作会提示服务器尚未放行；
重新连接账号的人可以立即继续。断开账号不受此限制：它会在对方平台上结束授权，原来的服务器也会失去授权。

1. 启动恢复好的服务器并检查：登录，打开几个空间。
2. 彻底停掉做备份的那台服务器。两台服务器使用同一批远程和邮件账号，会互相覆盖发布内容，并重复通知用户。
3. `petalbook backup held --data DIR` 显示有多少内容在等待，`petalbook backup release --data DIR` 放行
   （数据库不在目录里时，两者都要加 `--database`；服务器可以在运行，几秒内就会继续）。等待中的邮件会被丢弃，
   因为原来的服务器可能已经发过；加 `--send-mail` 则发送其中不到一天的邮件。已到期的提醒显示在应用里，不发邮件。

**恢复会撤销备份之后做过的事**，包括删除和安全措施。放行之前，请重新执行：备份之后删除的账号、
因举报移除的内容、被屏蔽或停用的人、已结束的会话和令牌、改过的密码。请在服务器之外保存一份名单，
列出最早一份现存备份之后删除的账号（审计日志里有它们的 ID）。出于同样的原因，旧备份应在固定期限后删除，
并在网站的隐私政策里写明这个期限：在此之前，已删除账号的数据仍在备份里。应用商店要求提供删除账号的途径，
并要求隐私政策说明数据保留多久，这是其中的一部分。备份里还有举报和被举报内容的副本，只能让有权查看它们的人接触备份。

**开发。** API 和网页端分开启动，网页端的开发服务器会把 `/api` 转到 API。
网页端的源码在 Core 的仓库里：

```bash
make run SPACE=~/notes
```

```bash
git clone https://github.com/PetalBook-Official/PetalBook-Core.git
npm --prefix PetalBook-Core/web ci
```

```bash
npm --prefix PetalBook-Core/web run dev
```

然后打开 http://localhost:5173 。网页端可以安装成应用（浏览器的「安装」或「添加到主屏幕」），
不支持离线使用。

- [设计与分期计划](docs/design.md)
- [HTTP 接口](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/docs/api.md)（在 Core 里）
- [翻译邮件](docs/mail-translation.zh-CN.md)
- [参与开发](CONTRIBUTING.zh-CN.md)：推送前跑 `make check`
- 验证
  - [Markdown 往返与浏览器编辑](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/spikes/markdown-roundtrip/README.md)
  - [搜索与列表的规模](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/spikes/search-scale/README.md)
  - [Go 端渲染与前端的一致性](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/spikes/render-parity/README.md)

PetalBook 是 [Rackbook](https://github.com/KazuhaHub/rackbook) 的姊妹项目，
登录协议层共用 [authcore](https://github.com/KazuhaHub/authcore)。

## 许可证

[AGPL-3.0](LICENSE)
