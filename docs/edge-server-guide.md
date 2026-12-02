# Edge Server 使用指南

## 概述

Edge Server 是部署在生产线边端设备上的服务，负责处理落纱操作、丝锭管理和数据同步。使用SQLite作为本地数据库，支持离线操作。

## 快速开始

### 1. 编译

```bash
# 编译Edge Server
go build -o bin/edge-server cmd/edge-server/main.go

# Windows
go build -o bin/edge-server.exe cmd/edge-server/main.go
```

### 2. 配置

Edge Server 通过环境变量配置：

| 环境变量 | 说明 | 默认值 | 必填 |
|---------|------|--------|------|
| `EDGE_ID` | 边端设备唯一标识 | `edge-001` | 否 |
| `DATABASE_PATH` | SQLite数据库文件路径 | `./edge.db` | 否 |
| `PORT` | HTTP服务端口 | `8081` | 否 |
| `JWT_SECRET` | JWT签名密钥 | `edge-secret-key-change-in-production` | 否 |
| `CENTER_URL` | 中心端服务地址 | `http://localhost:8201` | 否 |
| `CENTER_TOKEN` | 访问 Center 上传端点的设备凭证 | 无 | **是** |
| `SYNC_INTERVAL` | 兜底重试间隔 | `5m` | 否 |
| `EDGE_LOGIN_ALLOWED_CIDRS` | 允许登录的来源 IP 白名单（CIDR，逗号分隔） | 空（不限制） | 生产**是** |
| `EDGE_LOG_FILE` | 服务模式日志落盘目录（按天文件 `edge-YYYY-MM-DD.log`） | 空（仅 stdout） | 否（服务模式建议填） |
| `EDGE_ADMIN_USERNAME` | 首启初始管理员用户名（仅空库生效） | `edgeadmin` | 否 |
| `EDGE_ADMIN_PASSWORD` | 首启初始管理员密码（至少 8 位；不设则生成并落盘） | 空（自动生成） | 否 |
| `EDGE_BOOTSTRAP_DISABLE` | 跳过首启建号（账号由外部预置） | `false` | 否 |

> 以上变量与 `deployments/edge/.env.example`、`docker-compose.yml`、`deployments/edge/README.md`
> 的清单一致；单独讨论见下方各小节。

> **端口约定**：Center 默认 `8201`（`cmd/center-server`），Edge 默认 `8081`
> （`cmd/edge-server`）。两者都可被 `PORT` 覆盖，Edge 访问 Center 的地址由
> `CENTER_URL` 覆盖。本文示例统一按默认值书写；**现场最终端口仍待 CONF-13 确认**，
> 若与默认值不同，请同时修改 `PORT` 与 `CENTER_URL`，不要只改一端。

#### ⚠️ `EDGE_LOGIN_ALLOWED_CIDRS`：登录来源白名单（EDGE-065）

`POST /v1/login` 在校验账号密码**之前**先比对请求的直连来源地址，只有命中
任一 CIDR 才继续登录。不命中返回 `403`，响应与账号是否存在无关。

```bash
# 只允许工位网段登录（推荐按实际车间网段收窄）
export EDGE_LOGIN_ALLOWED_CIDRS="192.168.30.0/24,192.168.31.0/24"

# YAML 也可写成序列
EDGE_LOGIN_ALLOWED_CIDRS:
  - 192.168.30.0/24
  - 2001:db8:30::/64
```

- **空列表 = 不限制来源**，这是开发默认值。**生产必须填写**：边端工位账号一旦
  泄露，任何能访问 `8081` 的机器都可以尝试登录。
- 非法 CIDR 会导致**启动即失败**，不会带病运行；`/16`、`::1/128` 这类写法均支持。
- **只信任直连地址，不解析 `X-Forwarded-For`**。若边端部署在反向代理之后，
  请求来源恒为代理地址：此时应把代理地址加入白名单，或直接在代理层做来源限制，
  不要指望边端识别被代理转发的原始客户端 IP。
- 来源限制与「固定角色」是两个独立控制：白名单决定「哪些机器能尝试登录」，
  用户角色仍由本地 `users` 表决定，二者不可互相替代。

### 关于 `EDGE_ID` 与 `CENTER_TOKEN`（部署时最容易出错的两项）

**`EDGE_ID` 必须与 Center 注册的 `edge_code` 完全一致。** Center 的设备鉴权第三重会拿
URL 里的 `:code` 与凭证里的 `DeviceID` 比对，二者不一致会直接 403。注册设备用管理员用户
JWT 调用 `POST /v1/edges`。

**`CENTER_TOKEN` 是必填项，缺失时进程会立即退出**（`log.Fatal`）—— 在
`restart: unless-stopped` 下表现为容器崩溃循环。获取方式：

```bash
# 在 Center 上，用管理员用户 JWT（先 POST /v1/login 换取）
curl -X POST http://center:8201/v1/edges/line-01/token \
  -H "Authorization: Bearer $ADMIN_JWT"
```

**该凭证有有效期，且 Edge 不会自动续期。** 有效期由 Center 的 `EDGE_TOKEN_TTL` 控制
（默认 30 天）。过期后上传返回 401，而 401 **不计入重试**，因此记录会静静停在
`pending`、调度器每 `SYNC_INTERVAL` 打一行日志、`/health` 仍然返回 ok —— 也就是
「看起来一切正常，但什么都没在同步」。到期前请重新获取 token 并重启 Edge 容器。

Center 侧相关环境变量：

| 环境变量 | 说明 | 默认值 | 必填 |
|---------|------|--------|------|
| `EDGE_TOKEN_TTL` | 设备凭证有效期 | `720h`（30 天） | 否 |
| `TRUSTED_PROXIES` | 可信反向代理的地址，逗号分隔 | `127.0.0.1/32,::1/128` | **是**（有代理时） |

#### ⚠️ `TRUSTED_PROXIES` 必须填**代理自身的地址**，不是整个网段

这是最容易配错、且配错后**不会报错**的一项。

Center 的设备鉴权第四重校验会把 `ClientIP()` 与设备注册的 `ip_address` 比对。Gin 只有在
请求确实来自**可信代理**时，才会采用 `X-Forwarded-For` 里的值作为 `ClientIP()`。

如果按直觉把 Edge 与代理所在的整个网段写进去（例如 Edge 在 `192.168.2.84`、代理在
`192.168.2.1`，于是填 `192.168.2.0/24`），那么 **Edge 自己的地址也被视为可信**。此时
Edge 直接发来的请求里若带 `X-Forwarded-For`（或经其它路径注入），Gin 会把这个头当作
权威来源，`ClientIP()` 就变成了攻击者可控的值 —— 第四重校验形同虚设。

**正确写法：只填代理自身的地址。**

```bash
# 正确：只信任代理那一跳
TRUSTED_PROXIES=192.168.2.1/32

# 错误：把 Edge 所在网段也算作可信来源
TRUSTED_PROXIES=192.168.2.0/24

# 多个代理时逐个列出
TRUSTED_PROXIES=192.168.2.1/32,192.168.2.2/32
```

未配置时只信任本机回环（`127.0.0.1/32,::1/128`）—— 此时若 Center 在代理之后，
所有 Edge 都会被识别为代理自身的 IP，第四重校验会**全部失败**。

#### ⚠️ Center 的应用端口必须只对代理开放

Center 的第四重校验依赖「请求确实经过了代理」。如果 Edge 能直连 Center 的应用端口，
就可以完全绕过代理：

- 代理通常承担 TLS 终止、访问控制与审计，直连等于把这三项全部跳过；
- 直连时 Center 看到的 `ClientIP()` 是 Edge 的真实地址，而**代理转发时看到的是代理地址**
  —— 两者不可能同时等于设备注册的 `ip_address`，因此「能直连」本身就意味着有人在
  绕过代理，或配置已经处于不一致状态。

部署要求：**Center 的应用端口只对代理开放**（防火墙/安全组层面），代理再对外提供服务。

```nginx
# 代理侧
location /v1/ {
    proxy_pass http://center:8201;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
}
```

### 3. 启动

**Linux/Mac**:
```bash
export EDGE_ID="line-01"
export DATABASE_PATH="/data/edge.db"
export PORT="8081"
export JWT_SECRET="your-secret-key"
export CENTER_URL="http://center.example.com:8201"

# 必填，缺失时进程立即退出（log.Fatal）
export CENTER_TOKEN="$(curl -s -X POST \
  http://center.example.com:8201/v1/edges/line-01/token \
  -H "Authorization: Bearer $ADMIN_JWT" | jq -r .data.token)"

# 可选，默认 5m
export SYNC_INTERVAL="5m"

./bin/edge-server
```

**Windows**:
```powershell
$env:EDGE_ID="line-01"
$env:DATABASE_PATH="C:\data\edge.db"
$env:PORT="8081"
$env:JWT_SECRET="your-secret-key"
$env:CENTER_URL="http://center.example.com:8201"

# 必填，缺失时进程立即退出（log.Fatal）
$env:CENTER_TOKEN="<从 POST /v1/edges/line-01/token 获取>"

# 可选，默认 5m
$env:SYNC_INTERVAL="5m"

.\bin\edge-server.exe
```

**Docker** (推荐):
```bash
docker run -d \
  --name edge-server \
  -p 8081:8081 \
  -v /data/edge:/data \
  -e EDGE_ID="line-01" \
  -e DATABASE_PATH="/data/edge.db" \
  -e JWT_SECRET="your-secret-key" \
  -e CENTER_URL="http://center.example.com:8201" \
  -e CENTER_TOKEN="${CENTER_TOKEN:?未设置 CENTER_TOKEN：容器会立即退出}" \
  -e SYNC_INTERVAL="5m" \
  igh-edge-server:latest
```

> 三个示例都包含 `CENTER_TOKEN`。缺失时进程会 `log.Fatal` 退出，在
> `restart: unless-stopped` 或 `Restart=always` 下表现为无限崩溃循环。
> 获取方式见上方「关于 `EDGE_ID` 与 `CENTER_TOKEN`」。

### 4. 健康检查

```bash
curl http://localhost:8081/health
```

响应:
```json
{
  "code": 0,
  "message": "success",
  "data": {
    "status": "ok",
    "edge_id": "line-01",
    "time": "2026-09-29T08:00:00+08:00"
  }
}
```

## 用户认证

### 账号来源

边端账号保存在本地 SQLite 的 `users` 表，与 Center 的账号**各自独立**：

- 密码哈希与 Center 使用同一套算法（bcrypt，`$2` 前缀），但边端不向 Center
  同步密码哈希 —— 哈希经网络落到每台工位机会成倍扩大凭证暴露面；
  历史遗留的 SHA-256 哈希会在登录成功后惰性迁移为 bcrypt；
- 边端离线时仍可登录与新增账号，不依赖 Center；
- 内置的 `edge/edge123` 已删除，升级后立即失效。

### 首次启动初始化

`users` 表为空时，`edge-server` 会创建一个初始管理员：

| 环境变量 | 说明 |
|---|---|
| `EDGE_ADMIN_USERNAME` | 用户名，默认 `edgeadmin`（3-50 位，不含空白） |
| `EDGE_ADMIN_PASSWORD` | 密码，至少 8 位；不设置则生成 20 位随机密码 |
| `EDGE_BOOTSTRAP_DISABLE` | 设为 `1` 时跳过建号（账号由外部预置） |

自动生成的随机密码**写入数据库同目录的 `initial-admin-password.txt`**
（POSIX 上权限 0600），日志只打印文件路径，不再打印密码本身：

```
⚠️  首次启动已创建边端管理员 "edgeadmin"。
⚠️  一次性临时密码已写入（仅此一份）：<DATABASE_PATH 所在目录>/initial-admin-password.txt
⚠️  读取并转存密码后请立即删除该文件；生产必须修改初始密码：用 cmd/edge-user reset-password 重置。
```

`0600` 是 **POSIX 语义**：仅属主可读写。Windows 没有 POSIX 权限位，
`os.OpenFile` 的 mode 参数会被忽略，文件直接**继承所在目录的 ACL** ——
以 LocalSystem 运行的服务默认只有管理员/系统可读，但若安装目录被放宽
（例如直接放在 `D:\` 根目录），密码文件也会跟着对普通用户可读。
Windows 部署时请现场收紧数据目录权限，例如：

```bat
REM 去掉继承来的 ACE，只保留 SYSTEM 与本机管理员（按现场服务账户调整）
icacls D:\igh-edge\data /inheritance:r /grant "SYSTEM:(OI)(CI)F" /grant "Administrators:(OI)(CI)F"
```

密码落盘而不是打日志，是因为边端常以 Windows 服务运行（见下文 SCM 托管），
控制台不可见，日志又可能被采集器转发、长期留存。落盘规则：

| 情形 | 行为 |
|---|---|
| 自动生成密码 + 本次首次建号 | 写入 `initial-admin-password.txt`，日志只打印路径 |
| `initial-admin-password.txt` 已存在 | 不覆盖，保留既有记录（路径仍会在日志中给出） |
| 管理员已存在（非空库） | 不建号、不写文件 |
| 密码来自 `EDGE_ADMIN_PASSWORD` | 不落盘 —— 运维已掌握该值，多一份明文只会扩大暴露面 |

- 二次启动不会新增、不会覆盖任何账号；非空库完全不动。
- `EDGE_BOOTSTRAP_DISABLE=1` 且空库时，进程仍会启动，但日志打印高危告警：
  所有工位写接口都会返回 401。
- 密码文件丢失或日志被采集器吞掉时，用 `cmd/edge-user reset-password` 重置。

### 账号运维：cmd/edge-user

边端没有账号管理界面，增删改账号通过 `cmd/edge-user` 完成。它直接打开
`DATABASE_PATH` 指向的同一个 SQLite 文件，**请在维护窗口、停止 edge-server 后执行**，
否则可能遇到 `database is locked`。

```bash
# 建工位账号（operator 才能写工位业务接口）
go run ./cmd/edge-user create -username op-site1 -role operator
# 省略 -password 时自动生成 20 位随机密码并只打印一次

go run ./cmd/edge-user list
go run ./cmd/edge-user reset-password -username op-site1
go run ./cmd/edge-user disable -username op-site1   # 旧 token 下一请求即 403
go run ./cmd/edge-user enable  -username op-site1
```

角色只允许 `operator`（工位账号）或 `admin`（维护账号）。读接口对 `viewer`
放行，写接口要求 operator 及以上；角色由服务端从库中读取，不信任 token 快照。

### 登录

```bash
curl -X POST http://localhost:8081/v1/login \
  -H "Content-Type: application/json" \
  -d '{
    "username": "op-site1",
    "password": "<账号密码>"
  }'
```

响应:
```json
{
  "code": 0,
  "message": "success",
  "data": {
    "token": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9...",
    "user": {
      "id": "0f3a2c9e-...",
      "username": "op-site1",
      "full_name": "一号线操作员",
      "role": "operator",
      "edge_id": "line-01"
    }
  }
}
```

JWT 的 `user_id` 是本地 `users` 表的 UUID，`roles` 来自库中角色。失败语义：

| 场景 | HTTP | code |
|---|---|---|
| 缺少用户名/密码、JSON 非法 | 400 | 10001 |
| 来源 IP 不在白名单 | 403 | 20004（固定消息，不区分账号是否存在） |
| 用户不存在 / 密码错误（响应完全相同） | 401 | 20001 |
| 账号已停用 | 401 | 20004 |
| 未带 token | 401 | 20001 |
| token 非法/过期 | 401 | 20002 |
| token 有效但被停用、删除或角色不足 | 403 | 20004（删除为 401/20001） |

**生产环境建议**:
- 配置 EDGE_LOGIN_ALLOWED_CIDRS，只放行工位所在网段；留空等于对任意来源开放
- 首次登录后立即重置初始密码
- 为每台工位建独立 operator 账号，不要共用
- 定期轮换 JWT 密钥
- 边端无登录限速，务必保持 8081 只在可信内网可达

### 使用Token

所有认证API都需要在请求头中携带JWT token：

```bash
curl -X GET http://localhost:8081/v1/doffing \
  -H "Authorization: Bearer <your-token>"
```

## API使用示例

### 落纱操作

#### 1. 创建落纱

当操作员在某个位号上执行落纱操作时调用：

```bash
curl -X POST http://localhost:8081/v1/doffing \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "spinning_line_id": "uuid-of-spinning-line",
    "spinning_position": 15,
    "lot_id": "uuid-of-current-lot",
    "operator_id": "uuid-of-operator"
  }'
```

响应:
```json
{
  "code": 0,
  "message": "success",
  "data": {
    "id": "doffing-uuid",
    "spinning_line_id": "line-uuid",
    "spinning_position": 15,
    "lot_id": "lot-uuid",
    "operator_id": "operator-uuid",
    "status": "pending",
    "doffing_time": "2026-09-29T10:30:00+08:00",
    "created_at": "2026-09-29T10:30:00+08:00",
    "updated_at": "2026-09-29T10:30:00+08:00"
  }
}
```

#### 2. 确认落纱

落纱完成后，记录实际数据：

```bash
curl -X PUT http://localhost:8081/v1/doffing/{id}/confirm \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "actual_weight": 5.2,
    "bobbin_number": "BOB-LINE01-20260929-001",
    "grade": "A"
  }'
```

#### 3. 取消落纱

如果落纱操作出现问题需要取消：

```bash
curl -X PUT http://localhost:8081/v1/doffing/{id}/cancel \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "reason": "设备故障，丝锭未成型"
  }'
```

#### 4. 查询落纱记录

```bash
# 查询所有落纱
curl "http://localhost:8081/v1/doffing?page=1&page_size=20" \
  -H "Authorization: Bearer <token>"

# 按状态筛选
curl "http://localhost:8081/v1/doffing?status=pending" \
  -H "Authorization: Bearer <token>"

# 按线体筛选
curl "http://localhost:8081/v1/doffing?spinning_line_id=<line-uuid>" \
  -H "Authorization: Bearer <token>"
```

### 丝锭管理

#### 1. 查询丝锭

```bash
# 查询所有丝锭
curl "http://localhost:8081/v1/bobbins?page=1&page_size=20" \
  -H "Authorization: Bearer <token>"

# 按批次筛选
curl "http://localhost:8081/v1/bobbins?lot_id=<lot-uuid>" \
  -H "Authorization: Bearer <token>"

# 按状态筛选
curl "http://localhost:8081/v1/bobbins?status=completed" \
  -H "Authorization: Bearer <token>"
```

#### 2. 丝锭称重

在落纱后对丝锭进行称重：

```bash
curl -X PUT http://localhost:8081/v1/bobbins/{id}/weigh \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "gross_weight": 5.8,
    "tare_weight": 0.6,
    "net_weight": 5.2
  }'
```

**重量验证规则**:
- 净重必须等于毛重减去皮重（允许0.01kg误差）
- 所有重量必须大于0

#### 3. 丝锭质检

质检员对丝锭进行质量检验：

```bash
curl -X PUT http://localhost:8081/v1/bobbins/{id}/inspect \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "grade": "A",
    "inspector_id": "inspector-uuid",
    "defect_note": ""
  }'
```

**等级标准**:
- `A`: 优等品
- `B`: 一等品
- `C`: 合格品
- `D`: 不合格品

### 托盘码垛（POY/FDY）

托盘由包装线在 Edge 侧产生，Center 只读。完整流程是**建盘 → 码盘 → 封托**，
每一步都由 Edge 自动排队上传到 Center。

#### 1. 创建托盘

```bash
curl -X POST http://localhost:8081/v1/pallets \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "lot_id": "<lot-uuid>",
    "level": 1
  }'
```

`pallet_code` 省略时由系统生成（`PLT-YYYYMMDD-<随机段>`）。初始状态 `building`，
三层重量均为 `null` —— 未称重与「称得 0 kg」是两件事。

#### 2. 丝锭码盘

```bash
curl -X POST http://localhost:8081/v1/pallets/{id}/pack \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"bobbin_ids": ["<bobbin-uuid>", "<bobbin-uuid>"]}'
```

- 丝锭必须与托盘属于同一批次，且不得已码在其它托盘上。
- 重复提交同一批丝锭是幂等的，不会重复计数。
- 码盘会把这些丝锭重新排队同步（`sync_status` 复位为 `pending`），
  否则 Center 拿不到 `pallet_code`，包装关系会永远缺失。

#### 3. 封托

```bash
curl -X POST http://localhost:8081/v1/pallets/{id}/seal \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"gross_weight": 210.5, "tare_weight": 20.5}'
```

净重默认按「毛重 − 皮重」计算，可用 `net_weight` 显式覆盖。只有 `building`
状态且已码入至少一枚丝锭的托盘可以封托；封托后状态推进到 `completed`，
不可再追加丝锭。

### 落纱桶

桶是落纱工位上的载具：单个落纱操作产出的丝锭按锭位（1-9）装进桶，
装满后整桶流转到下一工段。

#### 1. 创建桶

```bash
curl -X POST http://localhost:8081/v1/barrels \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"lot_id": "<lot-uuid>", "capacity": 9}'
```

`capacity` 省略时默认 9，`barrel_number` 省略时由系统生成（`BRL-YYYYMMDD-<随机段>`）。

#### 2. 按锭位装锭

```bash
curl -X POST http://localhost:8081/v1/barrels/{id}/load \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{
    "bobbin_ids": ["<bobbin-uuid>", "<bobbin-uuid>"],
    "spin_positions": [1, 2]
  }'
```

- `spin_positions` 与 `bobbin_ids` 必须一一对应且长度相同 —— 桶内锭位是
  物理位置，不能从丝锭自身的 `spinning_position`（线体位号）推断。
- 锭位须在 `1..capacity` 内，同一锭位不得被两枚丝锭占用。
- 丝锭必须与桶同批次，且不得已码盘；一个丝锭只能有一个上级容器。
- 装满后自动转 `full` 并记录 `filled_at`，不需要额外确认。

#### 3. 封桶

```bash
curl -X POST http://localhost:8081/v1/barrels/{id}/seal \
  -H "Authorization: Bearer <token>"
```

空桶不能封桶；重复封桶是幂等的。

### 纸箱（DTY 专属）

纸箱是 DTY 的包装环节：**先装箱，再按 8 箱/托盘码垛**。POY/FDY 丝锭直接
码到托盘上，因此**非 DTY 批次创建纸箱会被拒绝**。

```bash
# 建箱
curl -X POST http://localhost:8081/v1/cartons \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"lot_id": "<dty-lot-uuid>", "capacity": 12}'

# 装箱
curl -X POST http://localhost:8081/v1/cartons/{id}/pack \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"bobbin_ids": ["<bobbin-uuid>"]}'

# 封箱（body 可省略）
curl -X POST http://localhost:8081/v1/cartons/{id}/seal \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"total_weight": 62.5}'
```

- 装箱不得超过容量上限；丝锭不得已码盘或已装桶。
- 封箱的 `total_weight` 省略时按箱内丝锭净重累加（纸箱不称皮重；
  与托盘的「毛重 − 皮重」口径不同）。
- 封箱后不可再装箱。

#### 4. 封箱纸箱码垛（DTY）

封好的纸箱按 8 箱/托盘码到 carton 类型的托盘上。先建一个 carton 托盘：

```bash
curl -X POST http://localhost:8081/v1/pallets \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"lot_id": "<dty-lot-uuid>", "pallet_type": "carton", "level": 1}'

curl -X POST http://localhost:8081/v1/pallets/{id}/pack-cartons \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"carton_ids": ["<carton-uuid>", "<carton-uuid>"]}'
```

- `pallet_type` 两种取值：`bobbin`（默认，POY/FDY 直接码锭）与
  `carton`（DTY 码箱）。两者互斥：`pack` 只接受 bobbin 托盘，
  `pack-cartons` 只接受 carton 托盘。
- 纸箱必须**已封箱**且与托盘同批次；不得码在其它托盘上；重复提交幂等。
- 码垛后纸箱与托盘的同步状态都会复位，Center 才能收到挂载关系。

### 吊车

吊车是物流载具，一次能吊两个装满的落纱桶。

```bash
# 建车
curl -X POST http://localhost:8081/v1/modules \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"rfid": "E200-001"}'

# 装桶（1-2 个）
curl -X POST http://localhost:8081/v1/modules/{id}/load \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"barrel_ids": ["<barrel-uuid>", "<barrel-uuid>"]}'

# 更新状态
curl -X POST http://localhost:8081/v1/modules/{id}/status \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"status": "transporting", "current_location": "A 区 3 号货道"}'
```

- 两个挂位不能是同一个桶；一个桶同时只能在一台吊车上。
- 只装一个桶时，第二挂位会被清空。
- 状态取值：`loading` / `transporting` / `sorting` / `warehouse` / `idle`。
  不强制顺序流转 —— 现场可能跳过某一步，强制顺序只会逼操作员补一个
  不存在的中间态。
- 吊车不要求两个桶同批次：换批时工位上的残留桶会与相邻批次共车，
  强行要求同批反而逼操作员先卸后装。批次归属由桶自己携带。

### 数据同步

#### 1. 上传数据到中心端

```bash
curl -X POST http://localhost:8081/v1/sync/upload \
  -H "Authorization: Bearer <token>"
```

#### 2. 从中心端下载数据

```bash
curl -X POST http://localhost:8081/v1/sync/download \
  -H "Authorization: Bearer <token>"
```

**说明**: 上传已实现（不再是 stub）：采集 8 张表（批次/落筒/落纱桶/托盘/纸箱/吊车/丝饼/质检记录），
单批最多 100 条，按 `pending → synced/failed` 维护状态，单条记录最多重试 5 次；
`401/403` 不计重试（凭证失效时记录保持 `pending`）。除业务操作触发上传外，调度器每
`SYNC_INTERVAL`（默认 5 分钟）兜底重试。`failed` 记录需人工处理：

```bash
# mode=failed 只重置 failed；mode=all 全量重置。可选 table 限定单表。
# 可选 table 取值：lots/doffings/barrels/pallets/cartons/modules/bobbins/bobbin_grades
curl -X POST http://localhost:8081/v1/sync/resync \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"mode": "failed"}'
```

下载则拉取 Center 下发的权威基础数据（线体、等级字典），本地不产生业务写入。

## 响应格式

所有API使用统一的响应格式：

### 成功响应

```json
{
  "code": 0,
  "message": "success",
  "data": { ... }
}
```

### 分页响应

```json
{
  "code": 0,
  "message": "success",
  "data": [ ... ],
  "pagination": {
    "page": 1,
    "page_size": 20,
    "total": 100,
    "total_pages": 5
  }
}
```

### 错误响应

```json
{
  "code": 10001,
  "message": "参数错误: lot_id无效"
}
```

## 错误码

| 错误码 | 说明 |
|-------|------|
| 0 | 成功 |
| 10001 | 参数错误 |
| 10002 | 缺少参数 |
| 10003 | 参数格式错误 |
| 20001 | 未认证（未带 token / 用户不存在 / 密码错误） |
| 20002 | token 非法 |
| 20003 | token 已过期 |
| 20004 | 无权限（来源 IP 被拒、账号停用、角色不足） |
| 30001 | 业务规则错误 |
| 30002 | 当前状态不允许该操作 |
| 40001 | 资源不存在 |
| 40002 | 资源已存在 |
| 40003 | 数据冲突 |
| 50001 | 服务器内部错误 |
| 50002 | 数据库错误 |
| 50003 | PLC 错误 |

> 以上取值来自 `api/response.go` 的错误码常量；登录接口的 HTTP 状态与 code 组合见
> 上文「登录」小节。

## 数据库管理

### 备份

```bash
# 停止服务
systemctl stop edge-server

# 备份数据库
cp /data/edge.db /backup/edge-$(date +%Y%m%d-%H%M%S).db

# 启动服务
systemctl start edge-server
```

### 恢复

```bash
# 停止服务
systemctl stop edge-server

# 恢复数据库
cp /backup/edge-20260929-100000.db /data/edge.db

# 启动服务
systemctl start edge-server
```

### 清理

如果需要重置数据库：

```bash
# 停止服务
systemctl stop edge-server

# 删除数据库（⚠️ 所有数据将丢失）
rm /data/edge.db

# 启动服务（会自动创建新数据库）
systemctl start edge-server
```

## 生产部署建议

### 1. 使用Systemd服务

创建 `/etc/systemd/system/edge-server.service`:

```ini
[Unit]
Description=IGH Edge Server
After=network.target

[Service]
Type=simple
User=igh
Group=igh
WorkingDirectory=/opt/igh-edge
Environment="EDGE_ID=line-01"
Environment="DATABASE_PATH=/data/edge/edge.db"
Environment="PORT=8081"
Environment="JWT_SECRET=your-production-secret"
Environment="CENTER_URL=http://center.example.com:8201"
# 必填：缺失时进程 log.Fatal 退出，与下面的 Restart=always 组合会变成无限重启
Environment="CENTER_TOKEN=your-device-token"
# 可选：兜底重试间隔，默认 5m，必须为正数
Environment="SYNC_INTERVAL=5m"
ExecStart=/opt/igh-edge/bin/edge-server
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
```

启用服务:
```bash
sudo systemctl daemon-reload
sudo systemctl enable edge-server
sudo systemctl start edge-server
sudo systemctl status edge-server
```

### 1.1 Windows 服务（SCM）托管

Windows 现场无需 NSSM：`edge-server.exe` 内置 SCM 托管，由 SCM 拉起时自动进入
服务模式，SCM 的 Stop 与前台 Ctrl+C 走同一条优雅停机路径。

**默认只预演，不改动主机。** `-service` 只打印将执行的 `sc.exe` 命令；
只有额外加 `-service-exec` 才会真正调用 `sc.exe`：

```bat
REM 1. 先预演：打印 install 的完整命令序列（create / description / failure / start）
edge-server.exe -service install

REM 2. 确认无误后，在管理员 PowerShell/CMD 中真正执行
edge-server.exe -service install -service-exec

REM 查询服务状态（同样默认预演）
edge-server.exe -service status
edge-server.exe -service status -service-exec

REM 卸载：先 stop 再 delete
edge-server.exe -service uninstall -service-exec
```

`igh-center`（`center-server.exe`）的服务名是 `igh-center`，用法完全相同。

**风险与前置条件：**

- **默认预演是安全边界**：误敲一次 `install` 不会碰注册表/SCM。反过来，
  带 `-service-exec` 的 install/uninstall 需要管理员权限，会真实写入 SCM
  （即注册表 `HKLM\SYSTEM\CurrentControlSet\Services\igh-edge`）并设为自启，
  失败重启策略为 5s/10s/30s；请先在非生产机验证。
- **服务的工作目录是 `System32`，不是安装目录**：`DATABASE_PATH`、`CONFIG_FILE`
  等路径必须写绝对路径（例如 `DATABASE_PATH=D:\igh-edge\data\edge.db`），
  否则服务会在系统目录下建库/找不到配置。
- **服务读不到交互式会话的环境变量**：`CENTER_TOKEN`、`JWT_SECRET` 等请写进
  YAML 配置文件（`-config D:\igh-edge\config.yaml`，绝对路径）或系统级环境变量，
  不要依赖当前终端里临时 `set` 的值。
- **服务账户**：`sc.exe create` 未指定 `obj=` 时以 LocalSystem 运行，数据库与
  配置目录需保证该账户可读写；`sc.exe create` 本身也无法在命令行里传配置参数，
  服务启动时按上述绝对路径/环境变量取配置。
- `-service run` 没有 `sc.exe` 计划：它由 SCM 或前台直接启动进程时内部使用，
  不要手工传给 `-service`。
- 卸载用 `sc.exe stop` + `sc.exe delete`；stop 失败（服务本就没在跑）不会阻断
  delete，输出里会有警告。

#### 1.1.1 服务模式下的日志落盘

SCM 拉起进程时 stdout 不可见，默认的 `log` 输出等于直接丢弃，现场排障没有
依据。可设置日志目录让日志同时写 stdout 与按天文件：

| 变量 | 服务 | 示例 |
|---|---|---|
| `EDGE_LOG_FILE` | 边端 `edge-server.exe` | `EDGE_LOG_FILE=D:\igh-edge\logs` |
| `CENTER_LOG_FILE` | 中心端 `center-server.exe` | `CENTER_LOG_FILE=D:\igh-center\logs` |

- 值为**目录**，服务在该目录下生成 `edge-2026-12-02.log` / `center-2026-12-02.log`；
  跨日后下一次写入自动切换到新文件，同一日期重启则追加，不截断。
- 目录必须事先存在且服务账户可写；不可用时进程按启动失败退出并报错点名变量名，
  不会跑起来后静默丢日志。
- 留空（默认）或未设置 = 仅 stdout，开发行为不变。
- 服务读不到当前终端的临时环境变量，请用 `setx /M EDGE_LOG_FILE "D:\igh-edge\logs"`
  设置为系统级变量（改完需重启服务）。
- 文件权限按 `0600` 创建；Windows 会忽略 mode 并继承目录 ACL，请按前文
  `icacls` 的说明收紧日志目录权限。

### 2. 日志管理

```bash
# 查看实时日志
sudo journalctl -u edge-server -f

# 查看最近日志
sudo journalctl -u edge-server -n 100

# 按时间查询
sudo journalctl -u edge-server --since "2026-09-29 10:00:00"
```

### 3. 监控

建议监控以下指标：
- 服务运行状态
- HTTP响应时间
- 数据库大小
- 磁盘空间使用
- 内存使用
- 与中心端的同步状态

### 4. 安全建议

1. **网络隔离**: 将Edge Server部署在工业网络中，限制外部访问
2. **HTTPS**: 生产环境使用HTTPS（可通过Nginx反向代理）
3. **强密码**: 修改默认用户密码
4. **密钥管理**: 定期轮换JWT密钥
5. **访问控制**: 基于角色的权限控制
6. **日志审计**: 记录所有关键操作

## 故障排除

### 服务无法启动

检查日志:
```bash
sudo journalctl -u edge-server -n 50
```

常见问题:
1. 端口被占用: 修改`PORT`环境变量
2. 数据库文件权限: 确保服务用户有读写权限
3. SQLite驱动问题: 确认使用modernc.org/sqlite

### 无法连接到中心端

1. 检查网络连通性: `ping center.example.com`
2. 检查防火墙规则
3. 验证`CENTER_URL`配置正确
4. 查看中心端服务状态

### JWT认证失败

1. 检查`JWT_SECRET`是否正确
2. Token是否过期（2小时有效期）
3. 重新登录获取新token

## 技术支持

- **文档**: [docs/edge-api-test-report.md](docs/edge-api-test-report.md)
- **API文档**: Swagger UI (开发中)
- **问题反馈**: GitHub Issues

---

**版本**: v0.1.0  
**更新时间**: 2026-09-29  
**作者**: IGH Silkroad Team
