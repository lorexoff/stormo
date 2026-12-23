# No MCP server

AI agents use Stormo from the command line, as people do.

- Every agent that can work on code can run a command. The descriptions of the tools of an MCP server take room in
  each session, also in those that never run a test.
- One way to use it is tested once. The exit code and the last line, `next:`, tell an agent what to do; `--json` has
  the rest.
- A few lines in the file of instructions of the project are enough, and [`stormo init --agent` writes
  them](../agents.md#set-up-a-project).

The cost: an agent that cannot run commands cannot use Stormo.

Think again if such agents become common.
