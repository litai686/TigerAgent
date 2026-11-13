#!/usr/bin/env python3
"""
Rename all crush-related references to tigerAgent across the entire codebase.
"""

import os
import re
import sys

ROOT = os.path.dirname(os.path.abspath(__file__))
PROJECT_ROOT = os.path.dirname(ROOT)  # F:\trae\tigerAgent

# File extensions to process
EXTENSIONS = {
    '.go', '.md', '.yaml', '.yml', '.json', '.sh', '.ps1', '.nix',
    '.tpl', '.golden', '.html', '.sql',
}

# Files without extensions to process
NO_EXT_FILES = {'default', 'old'}

# Directories to skip
SKIP_DIRS = {'.git', '.workbuddy', 'node_modules', 'vendor'}

# Ordered replacement rules.
# Order matters: specific patterns must come before generic ones.
REPLACEMENTS = [
    # 1. Module path (must be first - replaces full import path)
    ('github.com/charmbracelet/crush', 'tigerAgent'),

    # 2. Specific environment variables (before generic CRUSH_ catch-all)
    ('CRUSH_SKIP_DATADIR_LOCK', 'TIGERAGENT_SKIP_DATADIR_LOCK'),
    ('CRUSH_CLIENT_SERVER', 'TIGERAGENT_CLIENT_SERVER'),
    ('CRUSH_SERVER_READY_TIMEOUT', 'TIGERAGENT_SERVER_READY_TIMEOUT'),
    ('CRUSH_DISABLE_METRICS', 'TIGERAGENT_DISABLE_METRICS'),
    ('CRUSH_DISABLE_DEFAULT_PROVIDERS', 'TIGERAGENT_DISABLE_DEFAULT_PROVIDERS'),
    ('CRUSH_GLOBAL_CONFIG', 'TIGERAGENT_GLOBAL_CONFIG'),
    ('CRUSH_CACHE_DIR', 'TIGERAGENT_CACHE_DIR'),
    ('CRUSH_GLOBAL_DATA', 'TIGERAGENT_GLOBAL_DATA'),
    ('CRUSH_SKILLS_DIR', 'TIGERAGENT_SKILLS_DIR'),
    ('CRUSH_PROFILE', 'TIGERAGENT_PROFILE'),

    # 3. Catch-all for any remaining CRUSH_ env vars
    ('CRUSH_', 'TIGERAGENT_'),

    # 4. Specific file/identifier names (before generic crush replacement)
    ('crush_dbg', 'tigerAgent_dbg'),
    ('crush_loop.log', 'tigerAgent_loop.log'),
    ('crush.db', 'tigerAgent.db'),
    ('crush.log', 'tigerAgent.log'),
    ('crush.lock', 'tigerAgent.lock'),
    ('crush.json', 'tigerAgent.json'),
    ('crush_info', 'tigerAgent_info'),
    ('crush_logs', 'tigerAgent_logs'),
    ('crush-hooks', 'tigerAgent-hooks'),
    ('crush-config', 'tigerAgent-config'),

    # 5. Go identifiers (PascalCase)
    ('CrushInfo', 'TigerAgentInfo'),
    ('CrushLogs', 'TigerAgentLogs'),
    ('PushPopCrushEnv', 'PushPopTigerAgentEnv'),
    ('createDotCrushDir', 'createDotTigerAgentDir'),

    # 6. Go identifiers (camelCase) and import aliases
    ('crushlog', 'tigerlog'),
    ('crushGlobal', 'tigerAgentGlobal'),
    ('crushCache', 'tigerAgentCache'),
    ('crushData', 'tigerAgentData'),
    ('crushSkills', 'tigerAgentSkills'),
    ('crushConfigDir', 'tigerAgentConfigDir'),

    # 7. Context file names
    ('CRUSH.local.md', 'TIGERAGENT.local.md'),
    ('CRUSH.md', 'TIGERAGENT.md'),
    ('Crush.local.md', 'tigerAgent.local.md'),
    ('Crush.md', 'tigerAgent.md'),
    ('crush.local.md', 'tigerAgent.local.md'),
    ('crush.md', 'tigerAgent.md'),

    # 8. Data directory references
    ('.crush/', '.tigerAgent/'),
    ('".crush"', '".tigerAgent"'),
    ('= ".crush"', '= ".tigerAgent"'),

    # 9. App name constant value
    ('appName = "crush"', 'appName = "tigerAgent"'),
    ('defaultDataDirectory = ".crush"', 'defaultDataDirectory = ".tigerAgent"'),

    # 10. Command Use value and standalone "crush" in quotes
    ('Use:   "crush"', 'Use:   "tigerAgent"'),

    # 11. Remaining generic lowercase crush -> tigerAgent
    #    (safe because charmbracelet doesn't contain "crush")
    ('crush', 'tigerAgent'),

    # 12. Remaining capitalized Crush -> tigerAgent (product name)
    ('Crush', 'tigerAgent'),

    # 13. Any remaining uppercase CRUSH -> TIGERAGENT
    ('CRUSH', 'TIGERAGENT'),
]


def should_process(filepath):
    """Check if a file should be processed."""
    # Skip files in SKIP_DIRS
    parts = filepath.replace('\\', '/').split('/')
    for skip in SKIP_DIRS:
        if skip in parts:
            return False

    # Check extension
    _, ext = os.path.splitext(filepath)
    if ext.lower() in EXTENSIONS:
        return True

    # Check no-extension files
    basename = os.path.basename(filepath)
    if basename in NO_EXT_FILES:
        return True

    return False


def process_file(filepath):
    """Apply all replacements to a single file."""
    try:
        with open(filepath, 'r', encoding='utf-8', errors='replace') as f:
            content = f.read()
    except (IOError, OSError):
        return False

    original = content
    for old, new in REPLACEMENTS:
        content = content.replace(old, new)

    if content != original:
        with open(filepath, 'w', encoding='utf-8') as f:
            f.write(content)
        return True
    return False


def rename_file(old_path, new_path):
    """Rename a file if it exists."""
    if os.path.exists(old_path):
        os.makedirs(os.path.dirname(new_path), exist_ok=True)
        os.rename(old_path, new_path)
        print(f"  Renamed: {old_path} -> {new_path}")
        return True
    return False


def rename_dir(old_path, new_path):
    """Rename a directory if it exists."""
    if os.path.exists(old_path) and os.path.isdir(old_path):
        os.rename(old_path, new_path)
        print(f"  Renamed: {old_path} -> {new_path}")
        return True
    return False


def main():
    changed_count = 0
    total_count = 0

    print("=" * 60)
    print("Step 1: Text replacements in all source files")
    print("=" * 60)

    for dirpath, dirnames, filenames in os.walk(PROJECT_ROOT):
        # Skip directories
        dirnames[:] = [d for d in dirnames if d not in SKIP_DIRS]

        for filename in filenames:
            filepath = os.path.join(dirpath, filename)
            if not should_process(filepath):
                continue
            total_count += 1
            if process_file(filepath):
                changed_count += 1
                rel = os.path.relpath(filepath, PROJECT_ROOT)
                print(f"  Modified: {rel}")

    print(f"\nProcessed {total_count} files, modified {changed_count} files.")

    print("\n" + "=" * 60)
    print("Step 2: Rename files and directories")
    print("=" * 60)

    base = PROJECT_ROOT

    # Rename tool files
    renames = [
        # Tool source files
        (f'{base}/internal/agent/tools/crush_info.go',
         f'{base}/internal/agent/tools/tigerAgent_info.go'),
        (f'{base}/internal/agent/tools/crush_info.md',
         f'{base}/internal/agent/tools/tigerAgent_info.md'),
        (f'{base}/internal/agent/tools/crush_info_test.go',
         f'{base}/internal/agent/tools/tigerAgent_info_test.go'),
        (f'{base}/internal/agent/tools/crush_logs.go',
         f'{base}/internal/agent/tools/tigerAgent_logs.go'),
        (f'{base}/internal/agent/tools/crush_logs_test.go',
         f'{base}/internal/agent/tools/tigerAgent_logs_test.go'),
        (f'{base}/internal/agent/tools/crush_logs.md.tpl',
         f'{base}/internal/agent/tools/tigerAgent_logs.md.tpl'),

        # Config file
        (f'{base}/crush.json', f'{base}/tigerAgent.json'),

        # Skill directories
        (f'{base}/internal/skills/builtin/crush-hooks',
         f'{base}/internal/skills/builtin/tigerAgent-hooks'),
        (f'{base}/internal/skills/builtin/crush-config',
         f'{base}/internal/skills/builtin/tigerAgent-config'),
    ]

    rename_count = 0
    for old, new in renames:
        if rename_file(old, new):
            rename_count += 1

    # Also rename directories
    dir_renames = [
        (f'{base}/internal/skills/builtin/crush-hooks',
         f'{base}/internal/skills/builtin/tigerAgent-hooks'),
        (f'{base}/internal/skills/builtin/crush-config',
         f'{base}/internal/skills/builtin/tigerAgent-config'),
    ]
    for old, new in dir_renames:
        if rename_dir(old, new):
            rename_count += 1

    print(f"\nRenamed {rename_count} files/directories.")

    # Remove old compiled binaries (will be rebuilt with new name)
    print("\n" + "=" * 60)
    print("Step 3: Remove old compiled binaries")
    print("=" * 60)
    for binname in ['crush.exe', 'crush_dbg.exe', 'crush', 'crush_dbg']:
        binpath = os.path.join(base, binname)
        if os.path.exists(binpath):
            os.remove(binpath)
            print(f"  Removed: {binname}")

    print("\nDone! All crush references have been renamed to tigerAgent.")
    print("Next step: run the build to verify.")


if __name__ == '__main__':
    main()
