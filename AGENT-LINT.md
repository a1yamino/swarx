# Agent lint

| Change | Check |
| --- | --- |
| A basic action also has a more advanced workflow | [L1](#l1-default-entry-points) |
| An action loads further items in a collection | [L1](#l1-default-entry-points) |
| A client reconnects, a logical record acquires a new process, or a test distinguishes revisions | [L3](#l3-reconnection-and-instance-identity) |

## L1 Default entry points

**Mistaken judgment.** A familiar label makes an advanced setup flow an appropriate default for a simpler action. Seeing an expected item label proves that an action loaded more items.

**Red flags.** The first click asks for an optional choice, creates a second kind of record, or shows controls for a workflow the user has not started. A pagination test assumes an item's position before inspecting the initial page, or treats a visible label as proof the next page finished loading.

**Prevention.** Match each action to the scope where it appears. A container-level action should not implicitly create a child. Keep advanced setup explicitly selectable. Gate individual features on their prerequisites while keeping access to shared controls wherever they have a use. When a guarantee applies to every item, enforce it at the shared lifecycle boundary and account for existing items saved with older defaults. For pagination tests, choose a target absent from the loaded initial page and wait for the new page's result before interacting with it.

**Falsification.** Start with empty storage, use the ordinary entry point, interact with the result, and inspect which records were created. Exercise the advanced path separately. For an unconditional guarantee, repeat the ordinary flow with a record created under the old default and with one the user explicitly ended. For pagination, verify that the target is absent before loading more, then bring it into view, activate it through the UI, and check the resulting content.

### Cases

- A terminal created without options used to lose automatic recovery when its host disappeared. The [process test](scripts/verify-terminal-retention.py) checks recovery from the ordinary launch path and verifies that ended terminals stay ended.
- Hiding collaboration controls also hid the only way to open the right sidebar from an ordinary terminal. The [workbench test](cmd/swarx-gui/gui_test.go) checks that Files and Changes can each open and close the inspector with no task attached.
- The file browser sorts each loaded directory listing after reading a bounded set of entries. On macOS the last file by name can already appear in the first page, so waiting for that name could let a click race the pending refresh. The [large-directory test](cmd/swarx-gui/file_browser_test.go) selects a file actually absent from the first page, waits for the expanded listing, and clicks the newly reachable file to verify its contents.
- When a narrower default panel shares an edge with notifications, visibility alone does not prove an action is reachable. The [Diff lifecycle test](cmd/swarx-gui/gui_test.go) clicks the merge action while the previous notification is still visible and checks the request.
- Adding a project from the sidebar registers an empty workspace. Only the project row’s add button starts a terminal. The [workbench test](cmd/swarx-gui/gui_test.go) inspects tasks, tabs and PTYs before clicking the project row.
- Opening a terminal from the [workbench](cmd/swarx-gui/gui_test.go) or [keyboard](cmd/swarx-gui/ux_polish_test.go) creates a hosted Shell without a collaboration task. The [conversation form](cmd/swarx-gui/task_forms_test.go) still creates a task when requested.

## L3 Reconnection and instance identity

**Mistaken judgment.** Seeing the old output or finding the same logical ID proves that the original process, selection, or authority survived.

**Red flags.** A test searches replayed text for an old marker. A new process inherits permission or recovery information solely because it occupies an old address. A delayed event changes the currently selected item. A long-lived client reuses startup context after a selection changes in place. A raw state comparison treats transient operating system flags as persistent settings. A fixture uses a truncated clock to distinguish successive revisions, or assumes a short-lived process will survive until the next sample.

**Prevention.** Keep the logical address distinct from the instance that owns live state. Bind authority and automatic recovery evidence to the intended instance. For an in-place selection change, resolve implicit targets at use time and distinguish an observed empty selection from missing evidence. Handle explicit exit, deletion and transfer as well as reconnect. A live label or icon should follow the foreground process, even when the containing session keeps its original name. Verify each visible location independently. Once the current instance is known, wait for its metadata instead of falling back to a previous instance at the same address. Give each distinct revision in a fixture a distinct identifier by construction. For a sampled transition, keep the intermediate instance alive until the observer reports it, then release it and verify the transition back.

**Falsification.** Switch away and back without performing unrelated actions. Verify the displayed selection and the next implicit action at each step, then replay an older observation. Change the association manually while holding the selection fixed, then check both the displayed target and the implicit action again. Check callers outside this lifecycle still resolve their own defaults. For user overrides, change the underlying selection while the override is active, reopen the view, then clear the override and verify the current selection. Update a display attribute after withdrawing recovery authority and verify the update does not restore that authority. Send a new, uniquely identifiable input *after* reconnecting. Verify its effect, the number of launches, and the resulting data. Switch the selection or owner first and confirm that the old instance can still do its own work but cannot act for its replacement. When checking restoration, exercise a fresh input and use a platform-native control to identify any transient status flags. For a stale-revision check, first verify that the old and new identifiers differ, then submit the old one and check the rejection.

### Cases

- The [project file browser](cmd/swarx-gui/file_browser_test.go) receives reads asynchronously. Switching to another workspace must discard old results even when the same relative path exists in both projects.
- A restored terminal can replay a convincing screen. The [process test](scripts/verify-terminal-retention.py) checks unexported shell state, fresh input, a single launch, offline exits and cold recovery. The [terminal selection test](cmd/swarx-gui/sidebar_interaction_test.go) switches from an existing tab to a new conversation.
- A saved native conversation may outlive its program. The [tab store](internal/store/agent_tabs.go) ties automatic recovery to the current PTY, the [state tests](internal/store/terminal_retention_test.go) cover late events and replacements, and the [binding regression](internal/daemon/terminal_binding_test.go) clears or replaces one binding while preserving its neighbor.
- A Shell can run Codex without changing the tab or creating a task. [PTY tests](internal/ptyhost/foreground_test.go) exercise foreground changes, and [workbench tests](cmd/swarx-gui/agent_tab_status_test.go) check how live activity affects a tab.
- After [terminal detach](cmd/swarx/cmd_attach.go), macOS can set `PENDIN` even when [terminal attributes](cmd/swarx/term_unix.go) are restored. Fresh input confirmed that the flag clears and that canonical input and echo work. A direct `tcsetattr` control reproduced the transition.
- The [verification report test](internal/swarm/handoff_stall_test.go) exercises a stale submission. Forcing the former clock-based fixture to reuse a SHA reproduced a successful report for what the test assumed were distinct commits. The [worktree stub](internal/swarm/swarm_test.go) now allocates a sequence number for each anchor.
- The [foreground process test](internal/ptyhost/foreground_test.go) holds an ordinary foreground job until the watcher reports the change, then releases it with terminal input and waits for the shell to regain the foreground.
- Recording session identity on read-only endpoints or copying a tab's last hook into a new task after returning to a plain shell caused cleared bindings to resurrect and stale sessions to leak across processes. The [daemon tab tests](internal/daemon/agent_tabs_test.go) and [rail status tests](cmd/swarx-gui/rail_status_test.go) verify write-only binding boundaries, same-PTY late-hook rejection, live-foreground verification, and live-only session matching.
- An interactive AGY process can switch conversations in place. The [real terminal check](scripts/verify-agy-context.py) exercises `/new` and `/resume` while idle and checks CLI and MCP task routing. The [workbench test](cmd/swarx-gui/rail_status_test.go) distinguishes an observed empty conversation from a missing observation.
- A terminal can switch its active conversation while the sidebar still shows the previous title. The [title tests](cmd/swarx-gui/rail_status_test.go) check the sidebar, header and palette, and the [rename tests](cmd/swarx-gui/tab_title_test.go) exercise manual overrides across reopening and reset.
