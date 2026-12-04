# VoyageFeed（航路行情）

模拟证券行情服务：一个 Go 进程持续生成《海贼王》角色标的的模拟逐笔成交，提供 REST 查询与 WebSocket 推送，PostgreSQL 17 持久化。**这是模拟行情，不能交易**——没有账户、委托、撮合和实盘接入。

## 目录与架构

```text
cmd/market-simulator/   入口：serve（运行）、dataset（数据构建）、verify（验收）
engine/                 随机成交生成：按逻辑时钟每步对每只标的独立抽样
store/                  PostgreSQL 读写：一步一事务、逐笔/快照/K 线同事务提交
httpapi/                REST 查询、WebSocket 接入、健康检查与监控
stream/                 订阅分发：水位跟踪、断线重连协议
dataset/                角色资料解析与发布文件构建（资料只作用于初始化和分类）
data/                   发布文件（dev.json / scale.json / release/one-piece.json）
compose.yaml            开发环境（项目 voyage-feed-v2，市场 one-piece-dev，端口 8787）
compose.full.yaml       正式环境（项目 market-simulator-full-v2，市场 one-piece-c1198-v2，端口 8789）
compose.scale.yaml      压测环境（项目 market-simulator-scale-v2，市场 one-piece-scale，1,500 标的，端口 8788）
scripts/preflight.sh    环境预检（工具链、镜像、容器网络、数据卷）
```

角色数据只决定初始标的池、初始价格和板块分类；市场启动后每只标的的涨跌独立随机，与其人气和剧情无关。引擎是随机生成成交，不是撮合。

## 快速开始

只运行服务只需要 Docker（含 Compose v2）。照做「查询与订阅」里的示例还需要 `curl` 和 `python3`，命令行订阅要另外下载 `websocat`（下载命令见该节）；「环境与验收」和「数据重建」两节的命令需要主机上有 Go 1.25。本文的命令由代理在 Ubuntu 24.04 + Docker 上按出现顺序执行过一遍（两条会一直跟随的命令是加超时跑的），结果见 RECORD 2026-11-25 23:55 条；浏览器脚本和下面的模块代理覆盖示例没有执行过。已知的环境坑（主机 `go` 不在 PATH、镜像拉取超时、容器间网络不通）见 PLAN「环境与依赖（跨机器同步用）」一节，换机首跑先执行 `sh scripts/preflight.sh`。

```sh
docker compose up -d --build --wait     # 起开发环境（数据库 + 行情进程），首次会构建镜像
docker compose ps                       # 两个容器都应为 healthy
curl http://127.0.0.1:8787/readyz       # 返回 ok
```

构建镜像时，容器内的 Go 模块代理默认是 `https://goproxy.cn,direct`（国内镜像）。换到别的网络环境时用环境变量 `VF_BUILD_GOPROXY` 覆盖，例如 `VF_BUILD_GOPROXY=https://proxy.golang.org,direct docker compose up -d --build`。构建日志会打印生效的代理地址和模块清单，模块来源可以从日志里查到。

查看日志与重启：

```sh
docker compose logs -f --tail 100 market   # 行情进程日志；-f 会一直跟随，Ctrl+C 退出
docker compose restart market              # 重启行情进程，数据库卷与水位保留
```

行情进程正常运行时不写日志，只有告警、错误和恢复才有输出；确认行情在走看 `/status`。

- **重启期间**：请求可能被拒绝连接（`curl` 报 `Connection refused`）、被重置，或者挂到客户端超时；就绪探测在本机三次实测里没有出现 503。以 `/readyz` 返回 `ok` 为恢复标志，三次都在 2.2 秒左右恢复。
- **进程崩溃**：行情进程自行异常退出后（例如写锁冲突、未预期的错误），容器按 `restart: unless-stopped` 自动重启，从持久水位接续；退出原因还在时会反复重启。数据库容器同样配置了自动重启（没有实测）。人为停止不会被自动拉起：`docker compose stop`、`down` 是这样，本机实测 `docker compose kill` 也是。
- **启动失败**：每次拨号最多5秒，迁移整体和发布分别最多30秒，失败连接清理另有2秒；这是单次尝试的阶段预算，总体启动可以持续等待。阶段超时日志保留阶段名，正常停止会取消等待。连不上数据库时进程会等待并自动重试，首次失败和之后每 30 秒记一条「数据库尚未就绪」。数据库明确拒绝（口令错误、库不存在、发布文件里的数据违反约束、权限不足），或配置与已保存值不一致时，进程立即以退出码 1 退出并打印原因；容器随后会按重启策略反复拉起（拉起节奏没有实测），看日志找原因。
- **数据库停顿**（连接挂住、请求不返回）：约 5 秒没有新提交后 `/readyz` 应答 503，在这之前它也挂着，直到客户端超时；一步事务 10 秒超时后，生成器放弃这条连接并释放写锁；数据库恢复后自动重新取锁、从持久水位接续，事件序号不缺。停顿期间 REST 查询没有时限，会挂到客户端超时，这是已知边界。停顿中执行停机本机实测 11 秒多，上限约 13 秒。

停止并保留数据卷（**`down -v` 会删掉已有行情，不要用**）：

```sh
docker compose down
```

再次 `up` 复用同一个卷和市场，行情从停机时的水位继续，停机期间模拟时间暂停、不追真实时间。

### 两个基线：旧卷与新卷

本机的 Compose 项目名带 `-v2`，对应 `random-v2` 规则的数据卷；改名前的项目名 `voyage-feed`、`market-simulator-full`、`market-simulator-scale` 对应 `random-v1` 规则的旧卷。**同一个 `market_id` 在旧卷和新卷里是两个互不相干的市场**（例如 `one-piece-dev` 在 `voyage-feed_db-data` 里是 v1 市场，在 `voyage-feed-v2_db-data` 里是另一个 v2 市场）。当前 `/status` 的 `model_version` 说明在用的是哪一个。

切换基线或换用另一个数据卷时，先断开订阅并清除客户端保存的旧游标。即使地址、`market_id` 和 `model_version` 都一样，也要从切换后的 `/snapshot` 获取新的 `as_of_seq`，再建立订阅。

启动旧基线（例如做对照或回滚）时显式指定旧项目名，并且**不要带 `--build`**，否则会用新代码覆盖旧镜像。两套开发环境都占 8787 端口，不能同时运行。上一节的停止步骤如果没做，先执行 `docker compose down`。

```sh
docker compose -p voyage-feed up -d --wait
curl http://127.0.0.1:8787/v1/markets/one-piece-dev/status    # model_version 应为 random-v1
docker compose -p voyage-feed down
docker compose up -d --wait                                  # 回到新基线，下面各节都假设它在运行
```

旧开发、旧压测项目的 `latest` 仍是 S4.6 之前的构建。旧正式项目（`-p market-simulator-full`）的 `latest` 已是 S4.6 之后的构建，不带 `--build` 起来的也是新代码接续 v1 市场。要回到 S4.6 之前的二进制，先执行 `docker tag market-simulator-full-market:pre-s4.6 market-simulator-full-market:latest`。

### 备份与恢复

行情数据在命名卷里（开发环境是 `voyage-feed-v2_db-data`）。用 `pg_dump` 备份成自定义格式：

```sh
docker compose exec -T db pg_dump -U voyage -d voyage -Fc > voyage-$(date +%F).dump
docker compose exec -T db pg_restore --list < voyage-$(date +%F).dump > /dev/null && echo 备份文件可读
```

再把备份恢复到一个空库里看一眼（不要覆盖正在使用的库）。文件名里的日期取的是备份当天，恢复更早的备份时把 `voyage-$(date +%F).dump` 换成实际的文件名：

```sh
docker compose exec -T db createdb -U voyage voyage_restore
docker compose exec -T db pg_restore -U voyage -d voyage_restore < voyage-$(date +%F).dump
docker compose exec -T db psql -U voyage -d voyage_restore -tAc "SELECT count(*) FROM market_events"
docker compose exec -T db psql -U voyage -d voyage -tAc "SELECT count(*) FROM market_events"
docker compose exec -T db dropdb -U voyage voyage_restore
```

上面这几条验证到「备份能恢复进一个空库」。行情进程在跑时两个行数会差几行（备份之后又有新成交），属正常。**让服务改用恢复出的数据继续运行没有验证过**：恢复较早的备份会让事件序号回退，连过的客户端会把重用的序号当成已读，规则是恢复后以**新的 `MARKET_ID`** 运行（见 DESIGN §7.1）。客户端切换到恢复后的市场时也须清除旧游标，重新取快照后再订阅。目前没有把恢复出的数据改挂到新市场 ID 的工具，需要手工改五张表里的 `market_id`，这一步既没有实现也没有验证。

导出逐笔做研究时带上模型版本，新旧版本的数据不要混用（在开发环境里执行，文件落在当前目录）：

```sh
docker compose exec -T db psql -U voyage -d voyage -c "\copy (SELECT m.model_version, e.* FROM market_events e JOIN market_instances m USING (market_id) WHERE m.market_id = 'one-piece-dev') TO STDOUT CSV HEADER" > events.csv
```

## 查询与订阅

```sh
# 市场状态（logical_tick 和 last_event_seq 持续前进；model_version 说明规则版本）
curl http://127.0.0.1:8787/v1/markets/one-piece-dev/status

# 快照 / 逐笔 / 板块 / K 线
curl http://127.0.0.1:8787/v1/markets/one-piece-dev/snapshot
# 历史从保留边界内读取：游标取 first_retained_seq - 1（写死 0 的话，逐笔清理后会得到 410）
FIRST=$(curl -s http://127.0.0.1:8787/v1/markets/one-piece-dev/status | python3 -c 'import json, sys; print(json.load(sys.stdin)["first_retained_seq"])')
curl -s "http://127.0.0.1:8787/v1/markets/one-piece-dev/events?after_seq=$((FIRST - 1))&limit=5"
curl http://127.0.0.1:8787/v1/markets/one-piece-dev/sectors
curl 'http://127.0.0.1:8787/v1/markets/one-piece-dev/bars?symbol=D14001F4649BOP&interval=1m'
```

按名称找标的（接口不支持按名称过滤，取列表后本地搜；列表按 `next_after_symbol` 翻页）：

```sh
curl -s http://127.0.0.1:8787/v1/markets/one-piece-dev/instruments | python3 -c '
import json, sys
for item in json.load(sys.stdin)["items"]:
    if "路飞" in item["name"]:
        print(item["symbol"], item["name"], item["sector"])'
```

WebSocket 订阅（用 `websocat`，或任何 WebSocket 客户端；不想装工具时见下方浏览器备选）。`websocat` 不是预装工具，Ubuntu 24.04 的默认软件源里也没有它。从 [GitHub Releases](https://github.com/vi/websocat/releases) 下载静态二进制到当前目录就能用，不用安装：

```sh
curl -L -o websocat https://github.com/vi/websocat/releases/download/v1.14.2/websocat.x86_64-unknown-linux-musl
chmod +x websocat && ./websocat --version
```

订阅（Ctrl+C 退出；已经把它放进 PATH 的话，把 `./websocat` 写成 `websocat`）。要在交互式终端里运行：`websocat` 在标准输入结束时也会跟着退出：

```sh
# 游标取有效快照的 as_of_seq：从快照时刻之后开始收（不要写死 0，清理后会 410）
AS_OF=$(curl -s http://127.0.0.1:8787/v1/markets/one-piece-dev/snapshot | python3 -c 'import json, sys; print(json.load(sys.stdin)["as_of_seq"])')
./websocat "ws://127.0.0.1:8787/v1/stream?market_id=one-piece-dev&after_seq=$AS_OF"
```

不装任何东西的浏览器备选。先在浏览器打开 `http://127.0.0.1:8787/readyz`（看到 `ok` 说明浏览器可达服务），按 F12 在**这个页面**的控制台粘贴：

```js
const base = 'http://127.0.0.1:8787/v1/markets/one-piece-dev';
let last;
let ws;
const open = (afterSeq) => {
  last = BigInt(afterSeq);
  const conn = new WebSocket(`ws://127.0.0.1:8787/v1/stream?market_id=one-piece-dev&after_seq=${last}`);
  ws = conn;
  conn.onmessage = e => {
    if (conn !== ws || conn.readyState !== WebSocket.OPEN) return;
    const m = JSON.parse(e.data);
    if (m.type === 'trade' || m.type === 'session') {
      const seq = BigInt(m.event_seq);
      if (seq !== last + 1n) {
        console.error('业务序号不连续', '应收', String(last + 1n), '实收', m.event_seq);
        conn.close();
        return;
      }
      last = seq;
    }
    console.log(m);
  };
  conn.onclose = e => {
    if (conn === ws) console.log('关闭码', e.code, '最后连续序号', String(last));
  };
};
// 游标取有效快照的 as_of_seq（不写死 0：逐笔清理后 0 会得到 410）
const sync = async () => {
  const res = await fetch(base + '/snapshot');
  if (!res.ok) throw new Error(`快照读取失败：HTTP ${res.status}`);
  const snapshot = await res.json();
  open(snapshot.as_of_seq);
};
sync().catch(console.error);
```

三点注意：

- **页面地址要和脚本连的地址同源**。脚本先用 `fetch` 取快照、再连 WebSocket，两步都受同源限制。页面用 `http://localhost:8787` 打开而脚本连 `127.0.0.1`，或者页面是本地文件（地址栏是 `file://`）时，第一步的 `fetch` 就被浏览器按跨域拦下（控制台报 `Failed to fetch` 一类错误），走不到建立连接那一步。不带 Origin 的本地程序（如 `websocat`）不受这条限制。
- **别在 https 页面的控制台连 `ws://`**，浏览器会按混合内容拦截。
- **要单独验证跨域 WebSocket 握手**，先在 `127.0.0.1` 的同源页面等到成交，再执行 `ws.close()`，记下打印的最后连续序号。随即打开 `http://localhost:8787/readyz`，重新粘贴脚本。看到 `Failed to fetch` 后执行 `open('实际序号')`，用引号包住刚才记下的十进制序号。Chromium 控制台会显示握手 HTTP 403，脚本会打印关闭码 1006。如果先收到 409 或 410，回到同源页取一个更新的序号再试。

主动断线用 `ws.close()`。看到关闭日志后，执行 `open(last)` 从最后连续消费的业务序号重连。遇到跳号或重复时，脚本会断开连接并保留最后连续序号。看到关闭日志后，执行 `sync().catch(console.error)` 重新取快照并订阅。连接每 5 秒发一次心跳（不占序号），长时间没有成交也能靠它确认连接是活的。心跳里的 `last_event_seq` 是当前进程最近一次提交的序号：进程刚启动、第一步提交前是 0，平时可能领先你实收的，都属正常；它只用来判活，续订游标始终用最后连续消费的业务序号。

连接后先收 `subscribed`（含 `replay_until_seq`），再收补发与实时业务事件。断开后用**最后连续消费的业务序号**重连续订；服务端返回 1013 关闭码时（可能是队列满或恢复断开，不依赖关闭文案判断），同样按最后连续序号重连。网络阻塞或强制关闭时可能收不到 1013，任何异常断线均采用该恢复方法。`MAX_STREAM_CLIENTS` 按已注册订阅数计，已被踢除但正在关闭的 socket 可能短暂存在。游标早于保留边界得到 410，需重新取快照再订阅；缺口超过 1024 得到 409，先用 `/events` 补历史。停止/重启期间：进程还在收请求时新订阅返回 503 `shutting_down`，属可重试错误，退避重试并以 `/readyz` 通过为恢复标志。

## 数据口径（重要）

- **时间字段**。`event_time` 是模拟时钟，每个逻辑步推进 1 秒。`generated_at` 是服务端在写入当步事件前采样的墙钟，当步事件共用该时间，对外显示毫秒。用它计算接收延迟时，结果包含事件写入、事务提交和分发。心跳与 `/status` 里的 `server_time` 是同源墙钟。研究模拟时间用 `event_time` 和 `logical_tick`。
- **市场全天运行**，按北京时间零点切换模拟日，没有开盘、午休和收盘。不是每秒都有成交；单只标的几十秒没有成交是正常现象，不是停摆。
- **空最新价**表示该标的尚未成交，参考快照里的参考价，不是停牌。
- **翻页与追平**：`/events` 的 `has_more` 只表示查询窗口内还有下一页，不是追平信号；晚于已提交序号的 `until_seq` 返回 400。分页用返回的 `next_after_seq` 续读。
- **序号顺序**：`event_seq` 全市场连续递增；同一 `logical_tick` 内按 `instrument_id` 排序，不代表跨标的的先后。
- **交易代码**是 12 位大写十六进制加 `OP` 后缀（如开发市场路飞 `D14001F4649BOP`）；DESIGN 第 6 节示例中的 `OP000123` 仅为占位，不是实际格式。
- **成交概率**：开发市场每标的每步 2000/10000；正式市场与压测市场均为 200/10000。三个环境的成交密度不同，不能混成一个收益样本。
- **手数**：每笔 1–10 手、每手 100 股，与价格和流通股独立。换手率和量价关系不是信息。
- **逐笔保留**：默认保留 7 个模拟日，过期删除；K 线长期保留，过期后不能用逐笔回算。过期游标订阅得 410，重新取快照再订。
- **比率字段**：`change_pct` 等是比率（0.01 = 1%），字段单位详见 DESIGN 第 12 节。
- **K 线查询**：`to` 只按 K 线起点筛选，返回周期的 `end_time` 可以晚于 `to`；未走完的周期 `complete=false`，其字段可能被后续请求改写，研究回测只用 `complete=true` 的周期。
- **流通比例**按角色身份近似：阵营负责人 30%、核心成员 50%、普通成员 70%、未知 50%。这是模型假设，不是交易所的自由流通盘。
- **模型版本**：`/status` 的 `model_version` 标明市场用的规则，新建市场一律是 `random-v2`。`random-v2` 的取整对涨跌对称；旧卷里的市场沿用 `random-v1`，它的取整在少数整数价位有单侧向上的微小偏差——**偏差有多大没有测过**，只知道方向。做漂移研究前先看版本，新旧版本的数据不要混成一个样本。
- **初始条件是构造性的**：初始价（人气档）、初始市值（章节数权重）与板块（阵营）在启动时由人物资料确定性生成，三者的截面相关不是市场信息；启动后的一切变动才是随机的。
- **这些不是故障**：市场全天运行没有开收盘；单只标的几十秒无成交、订阅流只见心跳是正常；「最新价」为空只是尚未成交，看参考价；重启期间连接被拒、停止期间 503 `shutting_down` 属预期，退避重试、`/readyz` 通过即恢复；重启后从停机水位继续、模拟时间暂停不补涨；服务只绑本机（127.0.0.1），别的设备打不开是设计不是坏了。

## 环境与验收

三环境宿主端口 8787/8788/8789 都只绑定 127.0.0.1 回环、外部不可达；下文 verify 命令里的 8787 是容器内视角。自动验收未覆盖或没有验证的场景，见 PLAN「S4.6 第二轮修订」末尾的登记表与 RECORD 2026-11-25 20:54 条；更早的见 RECORD 2026-11-19 11:20 补注。

环境准备（镜像、代理、已知环境坑）见 [PLAN.md](PLAN.md) 的「环境与依赖（跨机器同步用）」章节。

```sh
# 单元测试（不连数据库）
go vet ./... && go test -race ./...

# 预检脚本里旧式防火墙表判法的桩测试（用假的 sudo、iptables、docker，不碰真实环境）
sh scripts/preflight_test.sh

# 容器内测试构建（vet + race 单测）
docker build --target test .

# 独立数据库集成测试（两步分包，运行器已内置）
docker compose --profile test build integration
docker compose --profile test run --rm integration
docker compose --profile test stop test-db              # 测试用的数据库容器不会自己停，用完停掉

# 开发 Smoke（水位上涨、快照/逐笔/K 线、断线重连、REST 对照）
docker compose exec -T market /app/market-simulator verify \
  --base-url http://127.0.0.1:8787 --market one-piece-dev --profile smoke

# 正式环境与压测环境（独立端口与数据卷）
docker compose -f compose.full.yaml up -d --build --wait
docker compose -f compose.full.yaml exec -T market \
  /app/market-simulator verify --base-url http://127.0.0.1:8787 \
  --market one-piece-c1198-v2 --profile smoke

docker compose -f compose.scale.yaml up -d --build --wait
docker compose -f compose.scale.yaml exec -T market \
  /app/market-simulator verify --base-url http://127.0.0.1:8787 \
  --market one-piece-scale --profile scale   # 60 秒十路订阅压测

# 正式与压测环境用完停掉（数据卷保留）
docker compose -f compose.full.yaml down
docker compose -f compose.scale.yaml down
```

集成测试使用 `DATABASE_URL`。Compose 已配置专用 PostgreSQL 实例和 `voyage_test` 库。宿主直跑时使用同样隔离的实例和已创建的 `voyage_test`，连接角色须能创建测试 schema 并管理该库的连接。两步分包顺序见 PLAN，宿主直跑一律加 `-count=1`。验收以各命令退出码为准。

压测验收器在全部订阅确认后统一采样60秒，结束抓取固定目标，各客户端与服务端须在同一个额外5秒截止内追平；追平完成后最多再观察3秒，叫宽限。通过须同时满足下面八条判据和写入p95小于250毫秒。判据全部检查完再逐条列出，每条一行带实测值、门槛与是否通过，任一条不通过退出码非零。直方图桶或count缺失、非法或倒退仍立即失败。

- 区间内提交数（C1）：从起点抓取到宽限结束的实测秒数内，提交不少于这段秒数的九成五，向上取整（60秒窗口加3秒宽限时至少60次）。
- 踢除与数据库错误（C2）：同一段里 `market_stream_disconnects_total` 与 `market_db_errors_total` 的增量为0。
- 状态采样（C3）：窗口内 `/status` 成功采样不少于窗口秒数的九成五（60秒至少57次），成功的采样都是running。
- 结束时就绪（C4）：窗口结束时 `/readyz` 为200。
- 追平后前进（C5）：宽限内提交计数至少前进2。
- 请求质量（C6）：请求错误为0，`/status` 请求p95小于0.1秒。
- 事件密度（C7）：每路窗口内事件数不少于每秒25条（压测口径1500标的、每步2%成交概率，期望约每秒30条）。
- 每路收到延迟（C8）：每路的收到p95小于1秒。

同样长度的停摆落在计量区间内任何位置结论相同。已登记的边界：宽限最后约3秒才开始的停摆量不全；宽限里提交计数已前进满2次之后的停摆不在判定内。

压测输出图例：

- 通过与否以退出码为准。每条判据一行「scale 判据 编号 名称 实测=… 门槛=… 通过或不通过」，通过时也列；不通过的另按编号写一句带实测值的话。
- 「scale T0=… Tend=…」是窗口的起止时刻（UTC）；延迟与偏移都相对它们计。
- 「视角=主机」或「视角=容器」是验收器在哪里跑。在主机上跑时经端口映射访问，延迟数字不与容器内的口径比较。
- 每路的「实收」是这条连接连续消费到的最大序号；「水位差」是目标减实收，为负表示实收超过目标，属正常。
- 「追平耗时」相对窗口结束计，是主控首次观察到达到目标的时刻，只是上界。结束抓取时服务端已追平的话，服务端的值等于结束抓取完成偏移。
- 摘要行的「已提交、已发送」是窗口结束时那一次指标抓取的快照，两者之差是那一刻的服务端积压；服务端行的「最终已发送」是追平结束时的状态。
- 服务端的「已发送」是分发器入队的水位，不代表已经写到连接，送达以各路「实收」为准。
- 每路行的「事件」是这一路在正式窗口内收到的事件数，C7按每路判；摘要行的「事件」是各路的整数平均。
- 每路行的「收到p95」从事件写入前的生成时刻算起，包含数据库提交时间，每路都须小于1秒（C8）。摘要行的「合并收到p95」是各路样本合起来算的，只输出、不判定。
- 「写入p95上限」是直方图桶的上界，打印 0.100 表示 p95 落在 50 到 100 毫秒之间。
- 请求错误为0且 `/status` 请求p95小于0.1秒才通过（C6）。窗口末前几毫秒才发起、被窗口结束取消的那一次采样两边都不算。
- 「scale 只记录」一行是起点已提交的水位、采样里 `logical_tick` 连续未前进的最多次数、时钟倒挂（收到时刻早于生成时刻）的样本数，都不判定。
- 每路读到目标后由验收器主动断开。对端关闭若在自身取消生效之前被读到，仍然判失败；与取消同时发生的对端断开无法区分，不再判定（已知边界，见 PLAN）。
- 「指标抓取偏移」的方括号是相对 T0、Tend 的「请求发起、请求完成」两个偏移；起点第二个数恒为 0，因为 T0 定义为起点抓取完成。

压测后查看行情容器的日志和重启次数，验收器不替你查这两项：`docker compose -f compose.scale.yaml logs --no-color market` 正常为空；`docker inspect -f '{{.RestartCount}}' market-simulator-scale-v2-market-1` 正常为 0。写入端停摆由C1、C5判定；真实栈上的停摆负例N1做过一次（2026-12-04，写入端被挡8秒，C1与C3判不通过，退出码1），其余负例见 PLAN 的 R-13。成功的一跑实测63秒（60秒窗口加约3秒宽限），上限80秒。

## 数据重建

```sh
# 抓取上游三源到 data/raw（网络不可达时可离线提供同格式文件）
go run ./cmd/market-simulator dataset fetch --out-dir data/raw

# 以覆盖文件重建正式发布（数据变化时须换新的 MARKET_ID）
go run ./cmd/market-simulator dataset build \
  --characters data/raw/characters.html \
  --appearances data/raw/appearances.csv \
  --rankings data/raw/rankings.html \
  --source-manifest data/raw/sources.json \
  --cutoff-chapter 1198 \
  --overrides data/overrides.json \
  --out-dir data/release/one-piece-new
```

正式构建的新版本目录必须不存在；成功后包含 `dataset.json` 和 `dataset.report.json`，服务的 `DATASET_PATH` 指向新目录内的 `dataset.json`。新入口仅支持 Linux，以一次不可覆盖的目录重命名使两文件成对可见。已有发布不会覆盖；旧 `--out <file.json>` 保留为非原子导出，不用于成对发布。仅同步直接父目录，自动新建的祖先目录不在断电持久保证内。若提示“目录已发布，但父目录持久性确认失败”，保留并核查目标目录，勿直接重试覆盖。

`dataset fetch` 在 `data/raw/` 下已有快照时，每次都把结果存进 `data/raw/<时间戳>/`（内容相同也会存一份，约 2.4 MB），不覆盖现有的 `data/raw/` 下那几份文件；上面的构建命令读的是现有的那份。要用新快照重建，把输入路径换成新快照目录。源文件一变 `dataset_id` 就会变，即使算出的标的完全相同，已发布的市场也不能直接换用，要换新的 `MARKET_ID`。

换市场时使用新的 `MARKET_ID`（`compose.full.yaml` 的环境变量与 healthcheck 两处同步），不要修改已有市场的种子或数据集；历史市场数据保留在同一个库里。换 `MARKET_ID` 不换成交序列：抽样只由模型版本、种子、标的、逻辑步、用途和重试序号决定（`engine/sample.go`），不含市场 ID，同一数据文件、同一种子、同配置下新旧市场的成交序列相同；旧市场的数据也留在库里，换 ID 不释放磁盘。库里出现程序不认识的模型版本、或配置与已保存值不一致时，启动会直接失败并打印原因，进程自己不重试。正式板块标签多为自动归类，仅 17 个白名单板块经人工核对（68 条身份补录），其余 234 个板块含已知噪声、未经逐一验收，不作为研究依据（详见 RECORD 2026-11-19 12:06）。

容量参考（压测库实测，含索引：逐笔约 310 字节/行，1 分钟 K 线约 225 字节/根）：`market_events` 稳态约为「事件速率 × 7 × 86400」行，正式市场约 1850 万行、约 5.7 GB；`bars_1m` 无保留上限，正式约每分钟填充率 70% 计 ≈155 万行/日、约 350 MB/日。这个「日」是模拟日：每步 1 秒，1500 标的要连续运行一个真实日才攒出一个模拟日（2026-12-04 压测库实测 `bars_1m` 约 23.0 MB 对应 5904 个逻辑步，折算约 0.33 GB，见 RECORD）；开发样本只有 12 个标的，约为它的 1/125。这两个数字取自压测库，正式库没有单独测量；7 日清理还没有真实发生过，清理后的体积没有测。磁盘监控用 `/metrics` 的 `market_db_table_bytes`。

更多接口字段与参数详见 [DESIGN.md](DESIGN.md)；实施过程见 [RECORD.md](RECORD.md)。
