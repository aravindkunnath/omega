description: A command or file tool fails with "Operation not permitted", "Read-only file system" or no network, or cannot find a file or program that should be there.

omega runs its plugins and their commands in a sandbox, unless it was started with `--unsafe`. You cannot widen it, and must not try to get around it. Find out what is blocked, then tell the user the narrowest way to allow it and let them decide.

## Find the cause

Check that the sandbox is the reason before you blame it: a typo or a missing package looks much the same. On macOS a blocked path is refused ("Operation not permitted"). On Linux and WSL it looks missing ("No such file or directory") or read-only.

- A program on PATH that will not run, or cannot find its own files: run `ls -l "$(command -v NAME)"`. A link often leads to a folder that cannot be read, such as `~/.local/share/uv` or `~/.local/share/pipx`.
- A tool that reads its settings or packages from the home folder: its error usually names the path.
- "Read-only file system" or "Operation not permitted" when writing: only the project and `$TMPDIR` can be written.
- A name that does not resolve, or a refused connection: there is no network.

## Prescribe, the first that works

1. **Keep it inside.** For a cache or a settings folder that must be written, point the tool at `$TMPDIR` or the project with its own variable or flag, such as `UV_CACHE_DIR="$TMPDIR/uv"`. This needs nobody.
2. **Let the user run it.** For installing, downloading, pushing, changing git config or anything needing the network, give the exact command to run in their own terminal. Then carry on with its result.
3. **Allow one more folder to be read.** The user adds it to `~/.omega/plugins/system/plugin.json`, then types `/reload`:

       "sandbox": {"project": "write", "read": ["~/.omega/skills", "~/.local/share/uv"]}

   Keep what is already there. Name the smallest folder that works, never the home folder, and nothing holding keys or passwords (`~/.ssh`, `~/.aws`, `~/.config` as a whole, keyrings). This only allows reading, and applies in every project.
4. **Allow the network.** Only if the user wants commands to reach it. It lets any command send project files anywhere, so say that. `project` must stay, or the project can no longer be read:

       "sandbox": {"project": "write", "network": true, "read": ["~/.omega/skills"]}

5. **No sandbox.** Last resort: quit and start `omega --unsafe`. Commands then have the user's full rights.

`.git/config`, `.git/hooks`, `.omega/` and `.claude/` stay read-only whatever the manifest says: the user changes those.

Say in a few lines what failed, why, the fix you suggest and what it opens up. Once a plugin's manifest has been edited, an omega update no longer replaces it, and warns instead.
