Manage a structured task list for multi-step work; each task has pending/in_progress/completed state. Keep exactly one task in_progress at a time. Skip for simple or single-step tasks.

**CRITICAL: You MUST update todo status as work progresses:**
1. When starting work on a task, set it to `in_progress` (and set any previously in_progress task back to `pending`).
2. **Immediately after completing a task's work (e.g., after writing/editing files, running tests), call this tool again to set that task to `completed`.**
3. Before finishing your turn with a final answer, **always** ensure all completed work is reflected by calling todos to update status — never leave items as pending/in_progress when the actual work is done.
4. The UI displays completion as "N/Total" — leaving items pending makes it appear as 0/N even when all work is finished.
