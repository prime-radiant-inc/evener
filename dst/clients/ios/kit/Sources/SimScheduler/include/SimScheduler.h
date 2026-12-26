#ifndef EVENER_SIM_SCHEDULER_H
#define EVENER_SIM_SCHEDULER_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

// Every job of the Swift concurrency runtime, whatever executor it is for,
// waits here until the host's one thread runs it. Nothing runs outside
// sim_scheduler_drain, so a request's effects depend only on the requests
// before it and the seed.

// Takes over the runtime's global and main executors. Call before the first
// task is made.
void sim_scheduler_install(void);

// Restarts the job order and the process's randomness from `seed`. In seeded
// order the next job is drawn from the heads of all lanes: the main actor's
// jobs keep their order among themselves, as do one serial queue's, and jobs
// that threads of the real pool could run side by side may swap. In plain
// order jobs run as they arrived.
void sim_scheduler_reset(uint64_t seed, bool seeded_order);

// Hands over a job for a serial executor implemented in Swift.
void sim_scheduler_enqueue_serial(void *job, void *identity, uintptr_t implementation);

// Runs jobs until none is ready or `limit` have run. Returns how many ran.
uint64_t sim_scheduler_drain(uint64_t limit);

size_t sim_scheduler_ready(void);

// The app's timed work goes through its injected clock. A task that sleeps on
// the runtime's own clock has no time here and never wakes; this returns how
// many did since the last call, for the host to report.
size_t sim_scheduler_take_sleeps(void);

uint64_t sim_random_next(void);

// A trap in the app ends the process, as it ends the app on a phone. The
// open request is answered with "fatal" first; the message is on stderr.
void sim_report_crashes(void);

#endif
