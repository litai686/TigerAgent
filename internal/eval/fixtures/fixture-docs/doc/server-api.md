# fixture HTTP API

> 本文档是 fixture 内的权威 API 说明。仅作 eval 素材使用。

## 3. 会话接口

### 3.1 列出会话

```
GET /v1/workspaces/{id}/sessions
```

返回工作区内所有会话。

### 3.2 创建会话

```
POST /v1/workspaces/{id}/sessions
```

请求体：`{"title": "会话标题"}`。

## 5. 配置接口

### 5.1 设置配置字段

```
POST /v1/workspaces/{id}/config/set
```

写入单个配置字段。请求体为字段路径与值的键值对：

```json
{ "key": "options.debug", "value": true }
```

- `key` 使用点号分隔的 JSON 路径，例如 `options.auto_lsp`、`options.disabled_tools`。
- `value` 可以是字符串、布尔、数字或数组；写入前会做一次 schema 校验。
- 写入成功后返回 `null` 响应体与 `200 OK`；字段不存在时返回 `400`。
- 该接口只影响当前工作区的配置文件，不修改全局配置。

### 5.2 移除配置字段

```
POST /v1/workspaces/{id}/config/remove
```

请求体：`{"key": "options.debug"}`。

## 6. LSP 接口

### 6.1 列出 LSP 客户端

```
GET /v1/workspaces/{id}/lsp
```
