# Local backend

Each volume is a file in the directory, using the same layout as [volume format](volume-format.md). The local backend has no shared directory, shared fallback, or reclaim thread.

| Capability | `local` | `overlay` |
| --- | --- | --- |
| Storage | One `--dir` | `--local-dir` plus shared storage |
| `prepare` | Rejects cache options; otherwise a no-op | Builds local metadata from shared; checks supplied cache options against an existing layer |
| `sync` | Accepts rate limits and copies nothing | Publishes local changes |
| `reclaim` | Rejected | Levels 0, 1, and 2 |
| `follow` | Parent in the same directory | Parent in `local-dir` |
| Shared rate limits / cache / fallback | Invalid configuration | Supported where configured |
| `diff --name` | Requires two explicit paths | Compares local and shared layers of the same name |
| `info` | Prints the single volume | Prints both local and shared layers |
| `list volume` | Scans `--dir` | Merges names from both directories (prefers local size) |

Read, write, write-zeroes, flush, map semantics, and clone identity updates are shared with the single-file portion of overlay. Block numbers are chunk-local; see [volume-format.md](volume-format.md). Clone copies the file and updates identity and priority without discarding unknown global flags.

The single file contains both a [cache template](../operations/cubestorcli.md#per-volume-cache-settings) in the Global Header and the local settings in the Local Header. `create` and `import` set the template from CLI options (zero if omitted), never from the imported image. `clone` starts with the parent's template, not its local settings, and applies each explicit option. All three initialize the Local Header from the resulting template.

`local resize` only grows that file. It rejects shrink, a misaligned size, and a file that is open. Capacity beyond the current chunks appends sparse chunks without moving existing data. Follow uses a parent in the same directory. Parent growth, and child growth that does not pass the parent, keep follow. A larger child or a different chunk geometry reads the child's own copy.

The image must already exist when opened. `cubestorcli create` and `import` finish the header before the daemon can see it. The daemon-side `follow` toggle defaults to `true` (while `local clone` defaults to `--follow false` and requires `--follow true` to set `FOLLOW` in the child header); when follow is disabled, unchanged pages are read directly from the child's own local copy rather than the parent file.
