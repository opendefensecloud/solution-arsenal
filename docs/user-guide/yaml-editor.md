---
title: YAML Editor
weight: 55
---

The web UI YAML editor is available in **Userdata** when you create or edit a target or profile, and in **Values** and **Anti-affinity label selector** in the release form.

## Features

- **Editing:** Theme-aware YAML syntax highlighting, line numbers, active-line highlighting, line wrapping, and two-space indentation with visual guides.
- **Fullscreen:** **Maximize** expands the field. **Restore** or `Esc` returns the field and keyboard focus inline without losing your draft, selection, or undo history. There is no dedicated maximize shortcut; focus **Maximize** and press `Enter` or `Space`.
- **Validation:** Errors appear as you type. When a syntax error has a location, the editor underlines it and highlights its line. Assistive technology announces the error message. Invalid YAML blocks submission. The editor accepts JSON and treats blank optional fields as unset. On submission, the release form also checks that the anti-affinity selector has the shape of a Kubernetes label selector.

## Keyboard Shortcuts

`Mod` means `Ctrl` on Windows and Linux and `Command` on macOS. `Alt` means `Option` on macOS.

In editable fields, `Tab` and `Shift+Tab` move focus inline by default and indent or outdent in fullscreen. Switching between inline and fullscreen resets the Tab mode.

| Action | Shortcut |
| --- | --- |
| Indent / outdent | `Tab` / `Shift+Tab` in indentation mode, or `Mod+]` / `Mod+[` |
| Switch Tab between indentation and focus navigation | `Ctrl+M` (`Shift+Option+M` on macOS) |
| Insert an indented newline / a blank line below | `Enter` or `Shift+Enter` / `Mod+Enter` |
| Undo / redo | `Mod+Z` / `Ctrl+Y` on Windows/Linux or `Command+Shift+Z` on macOS; Linux also supports `Ctrl+Shift+Z` |
| Move line up / down | `Alt+Up` / `Alt+Down` |
| Duplicate line above / below | `Shift+Alt+Up` / `Shift+Alt+Down` |
| Delete line | `Mod+Shift+K` |
| Toggle YAML line comments | `Mod+/` |
| Select current line | `Alt+L` (`Ctrl+L` on macOS) |
| Expand selection to enclosing syntax | `Mod+I` |
| Exit fullscreen | `Esc` |

Standard navigation, selection, and clipboard keys also work; see CodeMirror’s [default](https://codemirror.net/docs/ref/#commands.defaultKeymap) and [history](https://codemirror.net/docs/ref/#commands.historyKeymap) keymaps for inherited bindings.
