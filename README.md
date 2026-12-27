# BTN-BNSP

Sparkle BTN 的 BitTorrent 扩展协议采集节点。通过 BEP 51 和入站 DHT 请求发现 infohash，限速执行 DHT 和 Tracker 宣告。仅接收入站 TCP 握手，读取 BEP 10 的扩展名后断开。同一 IP 冷却 600 秒。单独向 DHT 返回的 Peer 请求 BEP 9 元数据，校验 infohash 后提取公开种子的名称和总大小，不下载文件内容。

## Docker Compose 部署

在已克隆的仓库目录中，首次启动和后续升级都执行：

```sh
git pull
docker compose up -d --build
```

也可以直接使用 [GHCR 镜像](https://github.com/orgs/PBH-BTN/packages/container/package/btn-bnsp)，免去本地编译：

```sh
git pull
docker compose pull bnsp
docker compose up -d --no-build
```

推送到 `master` 或在该分支手动运行 Build 时，测试和二进制构建全部通过后，GitHub Actions 将 Linux amd64、arm64 镜像发布为 `ghcr.io/pbh-btn/btn-bnsp:latest`，并保留 `sha-<完整提交哈希>` 标签。若包为私有，请先用有读取权限的账号登录 GHCR。

访问 http://127.0.0.1:8080/ 查看仪表盘。请放行并转发 6881 的 TCP 和 UDP 端口。管理端口仅映射到本机，远程 Sparkle 请通过 HTTPS 反向代理访问。

默认配置下首次启动自动生成节点令牌。运行以下命令读取令牌，填入 Sparkle 后台「应用 → BT 扩展协议分析」的节点配置，请勿公开：

```sh
docker compose exec bnsp cat /data/token
```

SQLite 和自动生成的令牌保存在命名卷 `data`，重建容器时保留。`docker compose down -v` 会删除该卷。每个节点使用独立的卷。

可选配置写在仓库根目录的 `.env`，修改后重新执行启动命令：

- `BNSP_CONFIG` 指定要挂载的本机 YAML 文件，默认 `./config.yml`。
- `BNSP_PORT` 默认 6881，同时更改 TCP、UDP 监听端口、宿主机映射和对外宣告端口。
- `BNSP_WEB_PORT` 默认 8080，设置本机管理端口。
- `BNSP_TOKEN` 指定已有令牌时优先使用该值，跳过自动生成。此时以配置值为准，卷内旧令牌不会被覆盖。

## YAML 配置

程序启动时读取当前目录的 [config.yml](config.yml)。直接运行时可用 `-config /path/to/node.yml` 指定其他文件。未指定文件且默认文件不存在时沿用内置默认值。修改后重启生效。

建议将 `config.yml` 复制为 `config.local.yml`，在 `.env` 中写入 `BNSP_CONFIG=./config.local.yml`，避免本地改动影响后续拉取。两个本地文件均已加入 Git 忽略列表。Compose 以只读方式挂载配置，修改后运行 `docker compose up -d --force-recreate`。

| 字段 | 作用 |
| --- | --- |
| `port` | 直接运行的 TCP 和 UDP 端口 |
| `web` | 直接运行的管理监听地址 |
| `db` | 直接运行的 SQLite 路径 |
| `token` | 节点令牌，仅建议在私有配置中填写 |

命令行参数优先于 YAML。Compose 固定传入 `-port`、`-web` 和 `-db`，请通过上面的环境变量调整映射端口。

令牌依次取自非空的 `BNSP_TOKEN`、YAML 的 `token` 和 Docker 卷中的自动令牌。使用前两种方式时，`/data/token` 中的值不生效。直接运行时必须提供环境变量或 YAML 令牌。

## 直接运行

从 Actions 的 Build 任务下载对应系统的 artifact，或运行 `go build -o btn-bnsp .`。为每个节点设置独立的 `BNSP_TOKEN` 或 YAML 令牌（16–256 个不含空格的可打印 ASCII 字符，建议随机生成），然后启动：

```sh
./btn-bnsp -port 6881 -web 127.0.0.1:8080 -db torrents.sqlite
```

开放同一端口的 TCP 和 UDP。网页默认位于 http://127.0.0.1:8080/ ，每 15 秒刷新，仅显示汇总信息。跨主机部署时用 HTTPS 反向代理并限制管理端访问。Sparkle 后台「应用 → BT 扩展协议分析」填写节点来源和令牌。

## 节点采集策略

在 Sparkle 后台「应用 → BT 扩展协议分析 → 节点采集策略」设置采集开关、宣告间隔（5–3600 秒）和公开 Tracker（最多 8 个，留空仅用 DHT）。所有注册节点共用一份策略。每次拉取计数时同步，关闭采集后仍可拉取已有数据。

节点重启后等待首次认证下发，再按策略采集。策略仅驻留内存，断联时沿用最后一次有效设置，重启后重新等待。移除节点只停止同步，如需停机请关闭对应进程。仪表盘显示等待、采集或暂停状态。

升级时旧 YAML 中的 `enabled`、`seconds`、`trackers` 会被忽略，可删除。请从旧启动命令移除 `-trackers` 参数。

## 拉取协议

两个 POST 请求均使用 Authorization Bearer 认证。空数据返回 204。无需回执。

- `/v1/snapshot` 接受可选 JSON，如 `{"enabled":true,"seconds":10,"trackers":[]}`，空列表表示仅 DHT。返回最早一个 UTC 小时的 `id`、`hour`（Unix 小时）和 `counts`，取出后重置该批次。进程内仪表盘累计值保留到重启。
- `/v1/catalog` 返回 SQLite 文件。请求带 `Accept-Encoding: gzip` 时流式压缩并返回 `Content-Encoding: gzip`，不生成压缩文件。旧客户端仍可下载原始 SQLite。表为 `torrents(info_hash TEXT PRIMARY KEY, name TEXT, size INTEGER)`，未拿到元数据时后两列为空。传输期间新观测写入新库。发送成功即删除旧库，传输失败时保留一个 .pending 文件供重试。每个库上限约 240 MiB，满后等待拉取。每个目录只运行一个节点。

DHT 队列有容量限制。元数据获取每个宣告最多尝试三个候选 Peer，超过 4 MiB 或哈希不符时跳过。仅部署在允许公开 DHT 和 Tracker 通信的网络中。
