# Agent lint

| Change | Check |
| --- | --- |
| A client reconnects or a logical record acquires a new process | [L3](#l3-reconnection-and-instance-identity) |

## L3 Reconnection and instance identity

**Mistaken judgment.** Seeing the old output or finding the same logical ID proves that the original process, selection, or authority survived.

**Red flags.** A test searches replayed text for an old marker. A new process inherits permission or recovery information solely because it occupies an old address. A delayed event changes the currently selected item.

**Prevention.** Keep the logical address distinct from the instance that owns live state. Bind authority and automatic recovery evidence to the intended instance. Handle explicit exit, deletion and transfer as well as reconnect.

**Falsification.** Send a new, uniquely identifiable input *after* reconnecting. Verify its effect, the number of launches, and the resulting data. Switch the selection or owner first and confirm that the old instance can still do its own work but cannot act for its replacement.

### Cases

- A restored terminal can replay a convincing screen. The [process test](scripts/verify-terminal-retention.py) checks unexported shell state, fresh input, a single launch, offline exits and cold recovery. The [terminal selection test](cmd/swarx-gui/sidebar_interaction_test.go) switches from an existing tab to a new conversation.
- A saved native conversation may outlive its program. The [tab store](internal/store/agent_tabs.go) ties automatic recovery to the current PTY, the [state tests](internal/store/terminal_retention_test.go) cover late events and replacements, and the [binding regression](internal/daemon/terminal_binding_test.go) clears or replaces one binding while preserving its neighbor.
