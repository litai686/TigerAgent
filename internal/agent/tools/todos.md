Manage a structured task list for multi-step work; each task has pending/in_progress/completed state. Keep exactly one task in_progress at a time. Skip for simple or single-step tasks.

**CRITICAL - update status as work progresses:** set a task `in_progress` when you start it (and the previous one back to `pending`), and set it `completed` immediately after that work is done, before starting the next item. Before your final answer, make sure every finished item is marked completed - the UI shows "N/Total" and leaving finished items pending makes it look like nothing was done.

**Write back after EVERY item, never in one batch at the end.** The list is the live progress panel: one write-back at the end of the turn shows 0/N for the whole run. Always send the FULL list (every item, unchanged ones included) on each call.

Example - item 1 of 3 is done, item 2 is starting:
{"todos":[{"content":"Read the module","status":"completed","active_form":"Reading the module"},{"content":"Apply the change","status":"in_progress","active_form":"Applying the change"},{"content":"Run the tests","status":"pending","active_form":"Running the tests"}]}
