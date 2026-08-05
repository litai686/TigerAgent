---
name: vision-bridge
description: Use when the user needs to analyze an image file (e.g. a screenshot, photo, or diagram). If your model cannot process images directly (the view tool rejects them with "does not support image data"), run `admAgent vision <path>` to get a text description of the image, then continue working based on that description. Always use this when the conversation contains image attachments.
---

# vision-bridge — Image Recognition for Text-Only Models

Your model may not support image input. When you need to understand an image
file, do NOT try to read it with `view` (it will be rejected if your model
lacks image support). Instead use the vision bridge:

```sh
admAgent vision <image-path> [hint]
```

## How to use

1. Identify the image path (from the user's message, `<system_info>`
   attachments, or files on disk).
2. Run `admAgent vision <path>` (optionally with a short hint describing what
   to look for, e.g. `admAgent vision screenshot.png "提取错误信息"`).
   If `<system_info>` attachment guidance or a tool hint already provides a
   complete command (with the absolute path to the executable), run that exact
   command as-is — do NOT construct or guess the executable/image path yourself.
3. The command prints a concise plain-text description of the image on
   **stdout**. Continue the task based on that description.
4. If the command fails (non-zero exit code), read the error from **stderr**
   and relay it to the user.

## Behavior

- Supports PNG / JPEG / GIF / WebP / BMP, up to 20MB.
- Images are downscaled to at most 2048px before recognition.
- Uses the configured multimodal model (default: built-in `admImage-model`,
  which auto round-robins across available image backends).
- Exit codes: `0` success, `1` file/parameter/API error, `2` multimodal model
  unavailable (e.g. no image backend configured).

## Tips

- For screenshots with error messages or code, add a hint: `admAgent vision
  shot.png "描述界面内容并提取报错信息"`.
- If the description is insufficient, run again with a more specific hint.
- Multiple images: run once per image.
