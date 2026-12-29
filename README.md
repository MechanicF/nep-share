<div align="center">

<img src="web/static/favicon.svg" alt="NEP Share" width="68" height="68" />

# NEP Share

**单文件 Emby 多站点反代 & 主从机三网智能分流面板**

把多台 Emby 源站与手里闲置的线路鸡 / NAT 小鸡整合成丝滑的观影网络：<br/>
**源站账号永不外泄 · 电信/联通/移动智能分流 · 同源单 IP 防封 · 账号联动弹幕反代**

[![Release](https://img.shields.io/github/v/release/MechanicF/nep-share?style=flat-square&color=f95725&label=Release)](https://github.com/MechanicF/nep-share/releases)
[![CI](https://img.shields.io/github/actions/workflow/status/MechanicF/nep-share/ci.yml?branch=master&style=flat-square&label=CI)](https://github.com/MechanicF/nep-share/actions/workflows/ci.yml)
[![Docker](https://img.shields.io/badge/GHCR-yundu-2496ed?style=flat-square&logo=docker&logoColor=white)](https://github.com/MechanicF/nep-share/pkgs/container/yundu)
[![Go](https://img.shields.io/badge/Go-1.26+-00add8?style=flat-square&logo=go&logoColor=white)](go.mod)
[![License](https://img.shields.io/github/license/MechanicF/nep-share?style=flat-square&color=16a34a)](LICENSE)
[![LINUX DO](https://img.shields.io/badge/Community-LINUX%20DO-111827?style=flat-square)](https://linux.do)

[核心亮点](#核心亮点) · [界面预览](#界面预览) · [架构与分流](#架构与流量路径) · [快速部署](#快速部署) · [从机接入](#添加轻量从机vps--nat-小鸡) · [更新记录](CHANGELOG.md)

</div>

---

## 为什么做 NEP Share？

- **手里有多台线路鸡 / NAT 小鸡，想按三网就近加速 Emby**：一台主控统一管理，从机仅一个轻量 Go Agent（内存约 `15–25 MB`，支持 Debian / Ubuntu / Alpine / NAT 端口映射），电信 / 联通 / 移动各自按优先级、负载均衡与分时避峰自动调度。
- **想把 Emby 安全分享给亲友，不想暴露源站密码，也不想折腾多套地址**：给朋友发独立账号 + 专属固定后缀（如 `/alice`），朋友用自己的源站账号登录，NEP Share 只做反代、不代登；多服时朋友在自助页“服务器地址”一节按每个服的个人路由地址添加，打开对应地址即直达该服（切服时正在播放的视频不会被打断），还能防朋友忘关海外代理烧双倍流量。
- **遇到限 IP 的严格源站或赠送弹幕 API**：支持**同源单 IP 全链路**与**指定从机出口弹幕反代**（Fail-Closed 强绑定，从机离线直接拒绝，绝不回落主机 IP 泄露），且弹幕与分享账号有效期实时联动。

---

## 界面预览

<table>
  <tr>
    <td width="50%">
      <img src="docs/screenshots/isp-routes.png" alt="三网智能分流" />
      <p align="center"><b>三网智能分流 & 禁止海外代理 IP</b><br/><sub>电信 / 联通 / 移动独立排序、负载均衡、分时避峰与阻断熔断</sub></p>
    </td>
    <td width="50%">
      <img src="docs/screenshots/sites-danmaku.png" alt="站点与弹幕服务管理" />
      <p align="center"><b>多站点反代 & 弹幕服务管理</b><br/><sub>弹幕源可绑定指定从机出口（强绑定防泄露），支持一键测通</sub></p>
    </td>
  </tr>
  <tr>
    <td width="50%">
      <img src="docs/screenshots/share-users.png" alt="分享账号与按用户分配弹幕" />
      <p align="center"><b>分享账号管理 & 按用户灵活分配弹幕</b><br/><sub>服务端分页、搜索与筛选；弹幕源与站点解耦、跨站按人分配</sub></p>
    </td>
    <td width="50%">
      <img src="docs/screenshots/share-self.png" alt="朋友自助页" />
      <p align="center"><b>朋友自助页（/me）</b><br/><sub>每服一个个人路由地址、专属弹幕地址与播放器填写指引</sub></p>
    </td>
  </tr>
</table>

> 注：自助页截图为 `v1.9.3-nep.22` 之前版本；自 `nep.23` 起“客户端固定地址”与拖拽切服两块已移除，改为在“服务器地址”一节按服添加个人路由地址。

---

## 核心亮点

### 1. 主从机架构 & 三网智能分流（兼容普通 VPS 与 NAT 小鸡）
- **极简轻量从机**：同一个单文件二进制内置 `meridian agent` 从机模式，无数据库、无面板，内存仅占约 `15–25 MB`，支持 `systemd` 与 Alpine `OpenRC`。
- **NAT 友好 & 自动泛域名 HTTPS**：添加从机只需填**名称 + 对外端口**，首次心跳自动上报公网 IP 接入；可选绑定主机泛域名子域名，从机自动同步主控证书，任意端口同端口兼容 HTTP/HTTPS。
- **三网独立调度**：按**电信 / 联通 / 移动 / 其他**四个运营商分组拖拽排序，支持**手动优先级**、**按排序阶梯填满的负载均衡**与**分时避峰策略**；内置基于纯 Go 零依赖离线 `ip2region`（IPv4 + IPv6）的本地路由识别，不向任何第三方上传访客 IP。
- **三网主动阻断探测与自动熔断**：支持按单节点切换 **TCP 握手 / ICMP Ping / 关闭主动探测**（适配禁出站 TCP 的优化线路机），三地目标连续失败自动熔断切流并推送 Telegram 告警，恢复后自动复活。
- **防误开代理烧流量（主控 + 从机双端拦截）**：一键**禁止海外 / 非中国大陆 IP 连接 Emby**（返回 `403`），并支持**从机同步校验客户端 IP**——主控签发 `307` 播放票据时加密写入已核验大陆 IP，若视频流误走梯子或被转发盗链，从机直接 `403` 拒流并实时回传主控在朋友自助页顶部弹出直连规则提醒（管理面板网页、朋友自助页与从机心跳永远放行）。
- **高码率 4K 稳定转发**：主从机回源统一采用独立 **HTTP/1.1** 连接与 `128 KB` 转发缓冲，彻底避免多路 4K 并发挤占同一 HTTP/2 连接导致的卡顿与意外退出播放。

### 2. 严格源站保护 & 弹幕服务反代
- **同源单 IP 全链路模式**：针对限制多 IP / 跨区登录的严格 Emby 站，可将站点设为「同源单 IP 全链路」——登录、API、WebSocket、视频播放与注销全程经同一从机加密隧道（`/_yundu/egress` AES-256-GCM）出站，从机离线时 **Fail-Closed** 拒绝回落，绝不泄露主机 IP。
- **多源站账号负载均衡与故障切换（仅用于切服）**：同一站点保存多个源站账号时，切服按活跃会话最少排序、遇 `401 / 403 / 429` 自动换备用号；首次登录不换凭证，始终用朋友自己的源站账号直通。
- **专属弹幕服务（v1.5.10 新增）**：
  - 管理端可配置多个上游弹幕 API（隐藏上游地址与密钥）并绑定指定从机出口（同样 Fail-Closed 防泄露，支持一键连通性测试）；
  - **与 Emby 站点完全解耦**：在「分享账号」中可按用户灵活分配任意弹幕源（看其他 Emby 站点也能共用同一弹幕源）；
  - 每位用户拥有独立 `/dm/{id}/{token}` 链接，**实时联动账号生命周期**——未分配、账号过期、停用或流量耗尽立即返回 `403`，支持单用户一键重置凭证；
  - 分享用户自助页提供独立「弹幕服务」卡片、一键复制与 **SenPlayer / Forward / Hills / Yamby** 填写指引。

### 3. 亲友分享账号 & 自助体验
- **专属固定入口 + 个人路由地址**：为朋友分配专属后缀（如 `https://emby.example.com/alice`），客户端只需填这一个地址；朋友用自己的源站账号登录，NEP Share 只做反代。多个服时，朋友在自助页“服务器地址”一节按每个服的个人路由地址添加，打开对应地址即直达该服；切服通过无缝换服完成——新服登录成功后才切换，失败则保留当前会话，正在播放的视频不会被打断。
- **轻量登记，风控只留必要的**：朋友登录成功即登记 session，面板“已登录设备”可见；默认不限流量、不限设备。管理端仍可设有效期、流量额度与限速：过期 / 超额 / 停用的账号会在请求时被拦截（登录本身不拦截）；同时在线路数在播放请求时限流；设备数量上限只在管理员编辑账号时执行一次，登录时不强制踢人。同设备重复登录会替换旧会话，闲置 30 天以上的会话会被定期清理。
- **兑换码 / 卡密自助**：支持批量生成**续期码**与**开号兑换码**，朋友在自助页自助续期或在登录页凭码注册并自动分配专属后缀。
- **完善运维**：仪表盘实时观影监控、内置单线程回国测速、从机面板一键远程升级（SHA-256 校验原子替换，升级到面板的基础版本）、Cloudflare 泛域名证书自动续期、加密备份/还原、Telegram Bot 管理与告警。

---

## 架构与流量路径

```mermaid
flowchart LR
    Client["Emby 客户端 / 播放器<br/>(SenPlayer / Forward / Hills / Yamby)"]
    Master["NEP Share 主控 Master<br/>面板 · 分享账号鉴权 · 三网路由决策"]
    Edge["轻量从机 Agent (VPS / NAT)<br/>仅 ~20MB 内存 · 零数据库"]
    Emby["上游 Emby 源站"]
    Danmaku["上游弹幕 API<br/>(可限特定节点 IP)"]

    Client -- "登录 / 海报 / 弹幕(/dm/...)" --> Master
    Client -. "视频播放流 307 跳转直连<br/>(AES-256-GCM 票据)" .-> Edge
    Master -- "全链路 / 弹幕加密出口隧道<br/>(Fail-Closed 防泄露)" --> Edge
    Edge -- "独立 HTTP/1.1 回源" --> Emby
    Edge -- "指定出口 IP 访问" --> Danmaku
```

---

## 快速部署

### 方式一：Docker Compose（推荐）

首次启动时容器会自动生成 5 个独立随机密钥并持久化保存在 `./data/.meridian-secrets`，无需手动拼接复杂环境变量：

```yaml
services:
  yundu:
    image: ghcr.io/mechanicf/yundu:v1.9.3-nep.31
    container_name: yundu
    restart: unless-stopped
    # 小内存主机建议保留内存上限，避免解析高峰挤占整机
    mem_limit: 512m
    ports:
      - "9090:9090"
    volumes:
      - ./data:/app/data
    environment:
      - TZ=Asia/Shanghai
      - GOMEMLIMIT=400MiB
```

启动并查看首次初始化令牌（`SETUP_TOKEN`）：

```bash
docker compose up -d
docker compose logs yundu
```

打开 `http://<服务器IP>:9090`，使用日志中打印的 `SETUP_TOKEN` 创建管理员账号即可开始使用（生产环境建议在前端反代 HTTPS 或在面板内直接配置域名与 TLS 证书）。

> **升级镜像**：把 `image` 的 tag 改成新发布的 `v1.9.3-nep.N`，执行 `docker compose pull && docker compose up -d` 即可平滑升级，数据库与配置自动迁移保留。请用带 `-nep.N` 的固定 tag，不要用 `latest`。
>
> ⚠️ **不要点面板里的“检查更新 / 一键更新”**：它查询的是上游 SonthyR/EMBY 的发布，显示的“有新版”与 fork 的版本线无关；fork 没有合入一键热更新，点了只会提示不可用。升级请用上面说的换镜像 tag 方式。

### 方式二：Linux 一键安装脚本（裸机 systemd）

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/MechanicF/nep-share/master/install.sh)
```

---

## 添加轻量从机（VPS / NAT 小鸡）

在主控面板进入 **节点 → 添加从机**，填写**节点名称**与**对外端口**（NAT 机填外网映射端口，并按需指定监听端口），点击创建后直接复制面板生成的一键安装命令到目标服务器执行：

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/MechanicF/nep-share/master/install.sh) agent \
  --master https://你的主机面板域名 \
  --id 1 \
  --token 节点密钥 \
  --port 19090
```

彻底卸载从机（兼容 Debian / Ubuntu / CentOS 与 Alpine `ash`，不影响主机）：

```bash
curl -fsSL https://raw.githubusercontent.com/MechanicF/nep-share/master/uninstall-agent.sh | sh
```

---

## 从源码构建

需要 Go `1.26.11+` 与 Node.js `22+`（如需修改前端 UI）：

```bash
# 如修改了 ui/ 前端代码，先构建内嵌静态资源
cd ui && npm ci && npx vite build && cd ..

# 编译单文件二进制（零 CGO）
CGO_ENABLED=0 go build -trimpath -buildvcs=false -o yundu ./cmd/yundu
```

裸跑二进制前请设置 5 个互不相同的 32+ 字节密钥：`JWT_SECRET`、`UPSTREAM_HEADER_KEY`、`DYNAMIC_ROUTE_KEY`、`MERIDIAN_SECRET_KEY`、`SETUP_TOKEN`，然后运行 `./yundu --port 9090 --db ./data/yundu.db`。更多说明见 [docs/wiki](docs/wiki)。

---

## 版本与开源致谢

- 最新发布：`v1.9.3-nep.32-rc10` · [完整更新记录](CHANGELOG.md) · [Releases](https://github.com/MechanicF/nep-share/releases)
- **版本号说明**：`v1.9.3-nep.31` 里 `v1.9.3` 是上游 Yundu 的基线版本，`-nep.31` 是本 fork 在该基线上的第 31 次修订；只升 `-nep.N` 不动基线，基线升级时另行说明。
- **开源协议**：[MIT License](LICENSE)
- **致谢上游**：NEP Share 基于 [SonthyR/EMBY](https://github.com/SonthyR/EMBY)（Yundu）二次开发，Yundu 基于 [snnabb/Meridian](https://github.com/snnabb/Meridian) `v1.14.2`（MIT）二次开发，完整保留原作者版权声明；上游原始说明见 [docs/MERIDIAN-README.md](docs/MERIDIAN-README.md)。
- **社区交流**：欢迎在 [LINUX DO](https://linux.do) 社区交流使用体验与优化建议。
- **定位说明**：本项目面向个人多线路 Emby 体验优化与亲友小范围分享，请遵守所在地区法律法规及上游媒体服务器的使用条款。
