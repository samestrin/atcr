package cli

// axiPending is the gap list of the AXI coverage guard (cli/axi_coverage_test.go):
// visible commands that print text when piped and have a task scheduled to give
// them a TOON mode (epics 165.2 and 165.2.1). One entry per group, so the task
// that covers a group deletes its own entry and no two tasks edit one line.
// Epic 165.2.1 T4 deleted the last entry (debt maintenance), so every visible
// command now has an AXI mode or is a written exception.
var axiPending = map[string][]string{}
