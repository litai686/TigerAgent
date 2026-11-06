---
name: git-commit
description: Use when the user asks to commit changes, create a git commit, or "提交" 代码（git commit 相关请求）, or to create / update a pull request（PR、gh pr）。按标准流程检查改动、起草符合仓库惯例的提交信息、带署名提交，并以列表形式报告提交内容。
---

# Git 提交与 PR（列表形式报告）

标准流程：**并行看状态 → 分析改动 → 暂存相关文件 → 起草提交信息 → 带署名提交 → 列表报告**。
用户要求创建或更新 PR 时走文末的「PR」小节。

## 提交流程

### 1. 单条消息并行收集信息

一条消息内发起三个工具调用（速度关键，不要串行）：

1. `git status --short` — 工作区/暂存区状态、未跟踪文件
2. `git diff HEAD` — 全部未提交改动
3. `git log -n 5 --oneline` — 最近提交风格（沿用仓库惯例）

### 2. 分析变更

在 `<commit_analysis>` 中：

- 列出变更/新增文件，归纳性质（feature / enhancement / bug fix / refactor / test / docs）
- 推断改动目的与动机，评估影响面
- 检查是否含敏感信息（密钥、密码、token、内网地址等，如有则排除该文件或提示用户）
- 不要带进当前任务之外的无关文件

### 3. 暂存相关文件

```bash
git add <files...>
```

- 只添加本次任务相关的文件
- 对话开始前就已存在的、与本任务无关的改动不提交
- 本任务新增的未跟踪文件（测试、脚本、文档）一并加入

### 4. 起草提交信息

语言与格式**以仓库既有惯例为准**（第 1 步的 `git log` 就是依据）：

- 仓库历史采用中文提交说明时用简体中文，否则用英文
- 正文必须是圆点列表（每条以 `- ` 开头），按 接口 / 逻辑 / 前端 / 样式 / 文档 等维度逐条列出，覆盖本次提交的全部主要改动；不要写成一整段散文
- 每条以动词开头（新增/实现/修复/调整/统一/细化…），一条一件事，具体到做了什么
- 面向未来读者：不熟悉代码库的人只看提交信息也能明白解决了什么问题、带来什么影响

无论用什么语言，提交信息都必须满足：

- 首行不超过 72 字符，正文每行不超过 72 字符换行
- 动词要准确区分语义：新增能力用 add/新增，增强用 update/调整，修 bug 用 fix/修复；不要写「update files」这类泛化说法
- 不写代码标识符、文件名、函数名和实现细节，除非读者必须知道才能理解用户可见的影响
- 只有需要解释「为什么」「权衡」或必要背景时才加正文；纯内部改动也描述收益与维护结果
- 反例 → 正例：`fix: nil pointer in session.go` → `fix: prevent session loading from crashing on missing metadata`；
  `refactor: move PromptBuilder into internal/agent` → `refactor: make prompt assembly easier to maintain`
- 提交前用一句话自检：只读这条提交信息、不看 diff 的新人，能否明白解决什么问题、为什么重要、影响是什么

示例：

```
feat(bookmaker): 添加庄家输赢统计功能及相关页面

- 在统计分析接口中增加庄家盈亏估算字段，计算 pnl 及信心水平 bk_conf
- 实现基于注单水位差异的盈亏判定逻辑，识别判定敏感场次 verdict_unstable
- 新增 /bookmaker-matches 接口，支持分页查询庄家盈亏单场明细，含多条件筛选
- 新增前端页面 bookmaker-pnl.html 及专属样式，实现统计信息与明细动态展示
- 首页及统计分析页添加导航入口，统计页补充庄家意图定义及判定标准提示
- 统一接口参数校验及默认值处理，增加错误处理和加载状态提示
```

### 5. 创建提交

多行提交信息必须用 HEREDOC 传入，否则换行会被 shell 吞掉：

```bash
git commit -m "$(cat <<'EOF'
<提交信息首行>

<正文圆点列表>
EOF
)"
```

署名行（`Generated with` / `Assisted-by` / `Co-Authored-By`）**不要在本 skill 里自行编写**：
bash 工具描述的 `<git>` 段按 `attribution.generated_with` / `attribution.trailer_style` 配置渲染出
应当原样追加的 trailer（含真实模型 ID）；用户关闭署名时该段不出现，就不要再加。

- 能用 `git commit -am` 时优先用它，但仍不暂存无关文件

### 6. 验证

```bash
git show --stat --oneline HEAD && git status --short
```

- 确认提交成功、相关文件已进入本次提交
- 若 pre-commit hook 失败，重试一次；仍失败说明 hook 阻断了提交，报告给用户
- 提交成功但文件被 hook 修改（如格式化），必须 `git commit --amend --no-edit` 带上这些改动

### 7. 列表形式报告

**每一条记录都用 Markdown 无序列表 `-`**（包括提交概览行和每个文件行）：

```markdown
- 已提交 `<short-hash>`：`<标题>`，工作区干净
- `path/to/file.py` — 改动要点
- `path/to/file2.py` — 改动要点
- `path/to/new_test.py` — 新增测试
```

- 每条记录一行，统一以 `- ` 开头（`-` 后紧跟空格），不要编号、不要空项目符号、不要纯文本行
- 第一条为提交概览（short-hash、标题、工作区状态），其后每条一个文件
- 文件名已能说明意图的，一行内简要带过，保持简洁

## PR

用户要求创建或更新 PR 时（已配置 `gh` 时一律用 `gh` 命令，不要手拼 REST 请求，也不要猜 URL）：

### 1. 单条消息并行收集信息

`git status --short`、`git diff HEAD`、当前分支是否跟踪远端且不落后、`git log -n 5 --oneline`、
`git diff main...HEAD`（自主分叉以来的完整提交历史）。

### 2. 必要时建分支并提交

需要新分支就建；工作区有本次改动就按上面的提交流程先提交；需要 `-u` 跟踪远端时再用
`git push -u`（**只有用户明确要求 PR 时才允许 push**）。

### 3. 分析改动

在 `<pr_analysis>` 中：列出分叉以来的提交、归纳改动性质、推断目的与动机、评估影响面、
检查是否含敏感信息；不要用 git 之外的上下文。

### 4. 起草 PR 描述

- 摘要 1-2 条圆点，聚焦「为什么」；覆盖分叉以来的**全部**改动，不要只写最后一笔提交
- 语言简洁准确，避免「misc fixes」这类泛化描述
- 同样用第 4 步的自检：只看 PR 标题/正文能否看懂问题、意义与影响

### 5. 创建 PR

```bash
gh pr create --title "<标题>" --body "$(cat <<'EOF'

<摘要圆点>

EOF
)"
```

配置开启署名时，正文末尾同样追加 `<git>` 段渲染出的 trailer。

重要：**返回空响应**（用户直接看 `gh` 输出），并且**绝不修改 git config**。

## 注意事项

- 用户明确要求 commit / PR 时才动手；未明确要求绝不提交、绝不推送
- 暂存只加本任务相关文件；push、`git config`、`-i` 模式、空提交、rebase 一律 `-m` 等限制见
  bash 工具描述的 `<git>` 段，本 skill 不重复列出
