package e2e

// e2eBuildTag is the build tag the end-to-end tests build the scheduler
// with: it adds the test-only switches (cmd/llm-scheduler/testcgroup_e2e.go,
// LLM_SCHEDULER_TEST_CGROUP), which the release build does not contain.
const e2eBuildTag = "potluck_e2e"
