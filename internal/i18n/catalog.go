package i18n

// catalog maps a language to its translation table. Each table is keyed by the
// exact English source string used at the call site (see S/T in i18n.go). When
// a source string has no entry the English text is returned unchanged, so the
// UI degrades gracefully for untranslated strings.
//
// Only Simplified Chinese (zh-CN) is translated; English (en) is the base
// language and needs no table.
var catalog = map[Language]map[string]string{
	LangZH: {
		// --- UI placeholders (model/ui.go) ---
		"Ready!":                 "准备就绪！",
		"Ready...":               "准备就绪…",
		"Ready?":                 "准备好了？",
		"Ready for instructions": "等待指令",
		"Working!":               "工作中！",
		"Working...":             "处理中…",
		"Brrrrr...":              "Brrrrr…",
		"Prrrrrrrr...":           "Prrrrrrrr…",
		"Processing...":          "处理中…",
		"Thinking...":            "思考中…",

		// --- Logo (ui/logo/logo.go) ---
		"ADM-Agent is specifically developed for local large model adaptation":         "ADM-Agent 专门为本地大模型适配开发",
		" is specifically developed for local large model adaptation":                  " 专门为本地大模型适配开发",
		"Please use with ADM one-click local model deployment tool for better results": "请配合ADM一键部署本地模型工具使用效果更佳",
		"Our mission is to make large models affordable for everyone":                  "我们的宗旨是让人人都用得起大模型",
		"Current version: %s": "当前版本号：%s",

		// --- Key map help text (model/keys.go) ---
		"quit":                       "退出",
		"more":                       "更多",
		"commands":                   "命令",
		"models":                     "模型",
		"undo last turn":             "撤销上一轮",
		"suspend":                    "挂起",
		"sessions":                   "会话",
		"change focus":               "切换焦点",
		"toggle yolo":                "切换 Yolo 模式",
		"add file":                   "添加文件",
		"send":                       "发送",
		"open editor":                "打开编辑器",
		"newline":                    "换行",
		"add image":                  "添加图片",
		"paste image from clipboard": "从剪贴板粘贴图片",
		"mention file":               "提及文件",
		"cancel":                     "取消",
		"toggle details":             "切换详情",
		"toggle tasks":               "切换任务",
		"press again to cancel":      "再次按下以取消",
		"clear queue":                "清除队列",
		"focus chat":                 "聚焦聊天",
		"focus editor":               "聚焦编辑器",
		"less":                       "收起",

		// --- Header (model/header.go) ---
		" close": " 关闭",
		" open ": " 打开 ",

		// --- Sidebar (model/sidebar.go) ---
		"Thinking On":  "思考：开",
		"Thinking Off": "思考：关",
		"Reasoning %s": "推理 %s",

		// --- Pills (model/pills.go) ---
		"%d Queued": "%d 个排队中",
		"To-Do":     "待办",
		"open":      "打开",
		"close":     "关闭",

		// --- Onboarding (model/onboarding.go) ---
		"Would you like to initialize this project?": "是否初始化此项目？",
		"When I initialize your codebase I examine the project and put the result into an %s file which serves as general context.": "初始化代码库时，我会分析项目并将结果写入 %s 文件，作为通用上下文。",
		"You can also initialize anytime via ": "你也可以随时通过 ",
		"Would you like to initialize now?":    "是否现在初始化？",
		"Yep!":                                 "好的！",
		"Nope":                                 "不用",
		"Failed to mark project as initialized: %v": "标记项目已初始化失败：%v",
		"Failed to initialize project: %v":          "初始化项目失败：%v",

		// --- LSP (model/lsp.go) ---
		"LSPs":         "LSP",
		"unstarted":    "未启动",
		"stopped":      "已停止",
		"starting...":  "启动中…",
		"error":        "错误",
		"error: %s":    "错误：%s",
		"…and %d more": "…以及另外 %d 个",

		// --- MCP (model/mcp.go) ---
		"MCPs":         "MCP",
		"Docker MCP":   "Docker MCP",
		"%d tools":     "%d 个工具",
		"%d prompts":   "%d 个提示",
		"%d resources": "%d 个资源",

		// --- Skills (model/skills.go) ---
		"Skills": "技能",

		// --- Session (model/session.go) ---
		"Modified Files": "已修改文件",

		// --- Shared status / list values ---
		"None":     "无",
		"disabled": "已禁用",
		"current":  "当前",

		// --- Dialog core (dialog/dialog.go) ---
		"exit": "退出",

		// --- Commands dialog (dialog/commands.go) ---
		"Thinking Mode":       "思考模式",
		"Enable":              "启用",
		"Disable":             "禁用",
		"New Session":         "新建会话",
		"Switch Model":        "切换模型",
		"Summarize Session":   "总结会话",
		"Undo Last Turn":      "撤销上一轮",
		"Undid the last turn": "已撤销上一轮",
		"Undo the last turn?": "撤销上一轮对话？",
		"This will restore the working tree to the state before your last message: the assistant's file changes AND any manual edits you made since then will be discarded, along with the turn's messages and tool calls.": "这将把工作区恢复到你上一条消息之前的状态：智能体的文件改动以及你此后手动做的修改都会被丢弃，同时删除该轮的消息与工具调用。",
		"Undo": "撤销",
		"Keep": "保留",
		"compressed history messages": "条已压缩的历史记录",
		"press space to expand":       "空格展开查看原文",
		"Agent is busy, please wait before undoing the last turn...": "智能体正在工作，请稍候再撤销上一轮…",
		"Enable/Disable Thinking Mode":                               "启用/禁用思考模式",
		"Select Reasoning Effort":                                    "选择推理强度",
		"Toggle Sidebar":                                             "切换侧边栏",
		"Open File Picker":                                           "打开文件选择器",
		"Open External Editor":                                       "打开外部编辑器",
		"Enable Docker MCP Catalog":                                  "启用 Docker MCP 目录",
		"Disable Docker MCP Catalog":                                 "禁用 Docker MCP 目录",
		"Toggle To-Dos/Queue":                                        "切换待办/队列",
		"Toggle Queue":                                               "切换队列",
		"Toggle To-Dos":                                              "切换待办",
		"Notification Style":                                         "通知方式",
		"Toggle Yolo Mode":                                           "切换 Yolo 模式",
		"Toggle Plan/Yolo Mode":                                      "切换 Plan/Yolo 模式",
		"Toggle Help":                                                "切换帮助",
		"Initialize Project":                                         "初始化项目",
		"Disable Background Color":                                   "禁用背景色",
		"Enable Background Color":                                    "启用背景色",
		"Quit":                                                       "退出",
		"Commands":                                                   "命令",
		"Generating Prompt...":                                       "生成提示中…",
		"Language":                                                   "语言",
		"English":                                                    "英语",
		"Simplified Chinese":                                         "简体中文",

		// --- Quit dialog (dialog/quit.go) ---
		"Are you sure you want to quit?": "确定要退出吗？",
		"switch options":                 "切换选项",
		"confirm":                        "确认",
		"yes":                            "是",
		"no":                             "否",

		// --- Permissions dialog (dialog/permissions.go) ---
		"Permission Required":    "需要权限",
		"Path":                   "路径",
		"Desc":                   "描述",
		"URL":                    "链接",
		"File":                   "文件",
		"Directory":              "目录",
		"Tool":                   "工具",
		"Allow":                  "允许",
		"Allow for Session":      "本次会话允许",
		"Deny":                   "拒绝",
		"URL: %s\nFile: %s":      "链接：%s\n文件：%s",
		"Timeout: %ds":           "超时：%d 秒",
		"Starting from line: %d": "起始行：%d",
		"Lines to read: %d":      "读取行数：%d",
		"Directory: %s":          "目录：%s",
		"Ignore patterns: %s":    "忽略模式：%s",

		// --- Notifications dialog (dialog/notifications.go) ---
		"Auto":                                  "自动",
		"Automatically detect the best backend": "自动检测最佳后端",
		"Native":                                "原生",
		"Use system notifications (macOS/Linux/Windows)": "使用系统通知（macOS/Linux/Windows）",
		"OSC":                               "OSC",
		"Use terminal OSC escape sequences": "使用终端 OSC 转义序列",
		"Bell":                              "响铃",
		"Use terminal bell character":       "使用终端响铃字符",
		"Turn off notifications":            "关闭通知",

		// --- Models dialog (dialog/models.go) ---
		"Large Task":     "大型任务",
		"Small Task":     "小型任务",
		"Unknown":        "未知",
		"Find your fave": "找到你的最爱",
		"Choose a model for large, complex tasks":      "为复杂的大型任务选择模型",
		"Choose a model for small, simple tasks":       "为简单的小型任务选择模型",
		"To start, let's choose a provider and model.": "首先，让我们选择服务商和模型。",

		// --- Sessions dialog (dialog/sessions.go) ---
		"Enter session name":   "输入会话名称",
		"Delete this session?": "删除此会话？",
		"Rename this session?": "重命名此会话？",
		"delete":               "删除",
		"rename":               "重命名",
		"choose":               "选择",

		// --- API key input dialog (dialog/api_key_input.go) ---
		"Enter your API key...":                              "输入你的 API 密钥…",
		"Enter your %s Key":                                  "输入你的 %s 密钥",
		"Verifying your %s Key...":                           "正在验证你的 %s 密钥…",
		"%s Key validated.":                                  "%s 密钥已验证。",
		"Invalid %s Key. Try again?":                         "%s 密钥无效。重试？",
		"This will be written in your global configuration:": "这将写入你的全局配置：",

		// --- Arguments dialog (dialog/arguments.go) ---
		"Arguments":                          "参数",
		"next":                               "下一个",
		"previous":                           "上一个",
		"Required argument '%s' is missing.": "缺少必需参数 '%s'。",

		// --- File actions (dialog/actions.go) ---
		"unable to read the image: %v": "无法读取图片：%v",
		"file too large, max 5MB":      "文件过大，最大 5MB",

		// --- Common elements (common/elements.go) ---
		"via %s": "通过 %s",

		// --- Status / info messages (model/ui.go) ---
		"Agent is busy, please wait before starting a new session...": "智能体正忙，请等待新会话启动…",
		"Agent is busy, please wait before summarizing session...":    "智能体正忙，请等待会话总结…",
		"Agent is busy, please wait...":                               "智能体正忙，请稍候…",
		"Agent is working, please wait...":                            "智能体正在工作，请稍候…",
		"Cannot attach a directory":                                   "无法附加目录",
		"Docker MCP disabled successfully":                            "Docker MCP 已成功禁用",
		"Docker MCP enabled and started successfully":                 "Docker MCP 已成功启用并启动",
		"File is too big (>5mb)":                                      "文件过大（>5MB）",
		"File type is not a supported image format":                   "文件类型不是受支持的图片格式",
		"Message is empty":                                            "消息为空",
		"Paste is too big (>5mb)":                                     "粘贴内容过大（>5MB）",
		"Notifications set to: ":                                      "通知已设置为：",
		"Thinking mode ":                                              "思考模式 ",
		"Transparent background ":                                     "透明背景 ",
		"Reasoning effort set to ":                                    "推理强度已设置为 ",
		"Yolo mode ":                                                  "Yolo 模式 ",
		"Plan mode ":                                                  "Plan 模式 ",
		"Yolo mode!":                                                  "Yolo 模式！",
		"Plan mode!":                                                  "Plan 模式（只读计划）",
		"plan/yolo":                                                   "Plan/Yolo 切换",
		"Run a shell command":                                         "运行 Shell 命令",
		"Language set to: ":                                           "语言已设置为：",
		"enabled":                                                     "已启用",

		// --- Key map help text (model/keys.go, additional) ---
		"delete attachment at index i": "删除第 i 个附件",
		"cancel delete mode":           "取消删除模式",
		"add attachment":               "添加附件",
		"switch section":               "切换区块",
		"down":                         "向下",
		"up":                           "向上",
		"scroll":                       "滚动",
		"up one item":                  "上移一项",
		"down one item":                "下移一项",
		"scroll one item":              "滚动一项",
		"half page down":               "向下半页",
		"page down":                    "下一页",
		"page up":                      "上一页",
		"half page up":                 "向上半页",
		"home":                         "首页",
		"end":                          "末尾",
		"copy":                         "复制",
		"clear selection":              "清除选择",
		"expand/collapse":              "展开/折叠",
		"scroll left":                  "向左滚动",
		"scroll right":                 "向右滚动",
		"switch":                       "切换",
		"select":                       "选择",
		"new session":                  "新建会话",
		"move down":                    "向下移动",
		"move up":                      "向上移动",
		"insert next":                  "插入下一个",
		"insert previous":              "插入上一个",
		"accept":                       "接受",
		"move forward":                 "前进",
		"move backward":                "后退",
		"navigate":                     "导航",
		"close/exit":                   "关闭/退出",
		"switch selection":             "切换选择",
		"switch selection prev":        "切换上一个选择",

		// --- Permissions dialog (dialog/permissions.go, additional) ---
		"next option":           "下一个选项",
		"allow session":         "允许会话",
		"toggle diff view":      "切换差异视图",
		"toggle fullscreen":     "切换全屏",
		"scroll up":             "向上滚动",
		"scroll down":           "向下滚动",
		"Prompt: %s":            "提示：%s",
		"URL: %s\n\nPrompt: %s": "链接：%s\n\n提示：%s",

		// --- Reasoning / Notifications / Models / Sessions / Arguments dialogs (additional) ---
		"next item":             "下一项",
		"previous item":         "上一项",
		"Type to filter":        "输入以筛选",
		"toggle type":           "切换类型",
		"edit":                  "编辑",
		"Recently used":         "最近使用",
		"Sessions":              "会话",
		" Generating Prompt...": " 生成提示中…",
		"submit":                "提交",

		// --- API key input dialog (dialog/api_key_input.go, additional) ---
		"Enter your ":     "请输入 ",
		"Verifying your ": "正在验证 ",
		"%s Key":          "%s 密钥",
		" validated.":     " 已验证。",
		"Invalid ":        "无效的 ",
		". Try again?":    "。重试？",

		// --- Chat UI chrome (internal/ui/chat) ---
		"Canceled":                       "已取消",
		"Thought for ":                   "思考耗时 ",
		"Thinking":                       "思考中",
		"Summarizing":                    "总结中",
		"ERROR":                          "错误",
		"Canceled.":                      "已取消。",
		"Requesting permission...":       "请求授权…",
		"Waiting for tool response...":   "等待工具响应…",
		"WARN":                           "警告",
		"Loaded Image":                   "已加载图片",
		"Loaded Skill":                   "已加载技能",
		"Hook":                           "钩子",
		"Note":                           "提示",
		"Pending...":                     "处理中…",
		" · completed all":               " · 全部完成",
		" · starting task":               " · 开始任务",
		" · completed %d, starting next": " · 已完成 %d，开始下一项",
		" · completed %d":                " · 已完成 %d",
		"Running":                        "运行中",
		"No MCP servers found.":          "未发现 MCP 服务器。",
		"Job":                            "任务",
		"PID ":                           "进程 ",
		"Task":                           "任务",
		"Prompt":                         "提示",
		"Configured":                     "已配置",

		// --- Clipboard copy messages ---
		"Selected text copied to clipboard":                  "已复制选中文本到剪贴板",
		"Message copied to clipboard":                        "已复制消息到剪贴板",
		"Tool content copied to clipboard":                   "已复制工具内容到剪贴板",
	},
}
