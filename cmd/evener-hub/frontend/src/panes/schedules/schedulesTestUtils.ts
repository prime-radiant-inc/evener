import type { ScheduleJobView } from "@evener/appwire-client";

/** One schedule job with the fixture defaults, overridden as the test says. */
export function makeJob(overrides: Partial<ScheduleJobView> = {}): ScheduleJobView {
  return {
    id: "morning",
    name: "Morning PR review",
    enabled: true,
    cron: "30 8 * * MON-FRI",
    timezone: "America/Los_Angeles",
    session: "sticky",
    model: "anthropic/claude-sonnet-4-5",
    cwd: "/home/jesse/git/repo",
    prompt: "Review pull requests opened since the last run.",
    grace: "6h",
    maxRun: "45m",
    keepRuns: 20,
    createdBy: "file",
    ...overrides,
  };
}
