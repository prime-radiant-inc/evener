#include "SimScheduler.h"

#include <signal.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define SWIFTCALL __attribute__((swiftcall))

typedef struct {
  void *identity;
  uintptr_t implementation;
} ExecutorRef;

// swift_Concurrency's entry points and the hooks it consults before its own
// executors (stdlib/public/runtime headers call them "override hooks").
extern SWIFTCALL void swift_job_run(void *job, ExecutorRef executor);
extern SWIFTCALL ExecutorRef swift_task_getMainExecutor(void);

typedef SWIFTCALL void (*EnqueueOriginal)(void *job);
typedef SWIFTCALL void (*DelayOriginal)(unsigned long long delay, void *job);
typedef SWIFTCALL void (*DeadlineOriginal)(long long, long long, long long, long long, int, void *);

extern SWIFTCALL void (*swift_task_enqueueGlobal_hook)(void *job, EnqueueOriginal original);
extern SWIFTCALL void (*swift_task_enqueueMainExecutor_hook)(void *job, EnqueueOriginal original);
extern SWIFTCALL void (*swift_task_enqueueGlobalWithDelay_hook)(
    unsigned long long delay, void *job, DelayOriginal original);
extern SWIFTCALL void (*swift_task_enqueueGlobalWithDeadline_hook)(
    long long sec, long long nsec, long long tsec, long long tnsec, int clock, void *job,
    DeadlineOriginal original);

typedef struct {
  void *job;
  ExecutorRef executor;
} Entry;

static Entry *ready;
static size_t ready_count, ready_capacity;
static size_t sleeps;
static bool seeded;
static uint64_t order_state, random_state;

static uint64_t splitmix(uint64_t *state) {
  uint64_t z = (*state += 0x9e3779b97f4a7c15ull);
  z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9ull;
  z = (z ^ (z >> 27)) * 0x94d049bb133111ebull;
  return z ^ (z >> 31);
}

static void push(void *job, ExecutorRef executor) {
  if (ready_count == ready_capacity) {
    ready_capacity = ready_capacity ? ready_capacity * 2 : 64;
    ready = realloc(ready, ready_capacity * sizeof *ready);
    if (!ready) abort();
  }
  ready[ready_count++] = (Entry){job, executor};
}

static SWIFTCALL void enqueue_global(void *job, EnqueueOriginal original) {
  push(job, (ExecutorRef){NULL, 0});
}

static SWIFTCALL void enqueue_main(void *job, EnqueueOriginal original) {
  push(job, swift_task_getMainExecutor());
}

static SWIFTCALL void enqueue_delay(unsigned long long delay, void *job, DelayOriginal original) {
  sleeps++;
}

static SWIFTCALL void enqueue_deadline(
    long long sec, long long nsec, long long tsec, long long tnsec, int clock, void *job,
    DeadlineOriginal original) {
  sleeps++;
}

void sim_scheduler_install(void) {
  swift_task_enqueueGlobal_hook = enqueue_global;
  swift_task_enqueueMainExecutor_hook = enqueue_main;
  swift_task_enqueueGlobalWithDelay_hook = enqueue_delay;
  swift_task_enqueueGlobalWithDeadline_hook = enqueue_deadline;
}

// What an ended run left queued never runs, so the next one follows from its
// seed alone.
void sim_scheduler_reset(uint64_t seed, bool seeded_order) {
  ready_count = 0;
  sleeps = 0;
  seeded = seeded_order;
  uint64_t state = seed;
  order_state = splitmix(&state);
  random_state = splitmix(&state);
}

void sim_scheduler_enqueue_serial(void *job, void *identity, uintptr_t implementation) {
  push(job, (ExecutorRef){identity, implementation});
}

// The first entry of its lane may run next. Jobs for the generic executor
// each have a lane of their own.
static bool heads_lane(size_t index) {
  void *identity = ready[index].executor.identity;
  if (!identity) return true;
  for (size_t i = 0; i < index; i++)
    if (ready[i].executor.identity == identity) return false;
  return true;
}

static size_t pick(void) {
  if (!seeded || ready_count == 1) return 0;
  size_t heads = 0;
  for (size_t i = 0; i < ready_count; i++) heads += heads_lane(i);
  size_t chosen = splitmix(&order_state) % heads;
  for (size_t i = 0; i < ready_count; i++)
    if (heads_lane(i) && chosen-- == 0) return i;
  return 0;
}

uint64_t sim_scheduler_drain(uint64_t limit) {
  uint64_t ran = 0;
  while (ready_count && ran < limit) {
    size_t index = pick();
    Entry entry = ready[index];
    memmove(ready + index, ready + index + 1, (--ready_count - index) * sizeof *ready);
    swift_job_run(entry.job, entry.executor);
    ran++;
  }
  return ran;
}

size_t sim_scheduler_ready(void) { return ready_count; }

size_t sim_scheduler_take_sleeps(void) {
  size_t count = sleeps;
  sleeps = 0;
  return count;
}

uint64_t sim_random_next(void) { return splitmix(&random_state); }

// The runtime's source of randomness, which Double.random reads.
// Defined in the executable, it is found before libswiftCore's.
__attribute__((visibility("default"))) void swift_stdlib_random(void *buffer, size_t count) {
  uint8_t *out = buffer;
  while (count) {
    uint64_t word = splitmix(&random_state);
    size_t take = count < sizeof word ? count : sizeof word;
    memcpy(out, &word, take);
    out += take;
    count -= take;
  }
}

// What UUID() calls, which reads /dev/urandom in its original.
__attribute__((visibility("default"))) void _foundation_uuid_generate_random(uint8_t out[16]) {
  swift_stdlib_random(out, 16);
  out[6] = (out[6] & 0x0f) | 0x40;
  out[8] = (out[8] & 0x3f) | 0x80;
}

static void crashed(int signal) {
  static const char line[] =
      "{\"ok\":false,\"error\":\"the app crashed\",\"fatal\":true,\"effects\":[],\"nextTimer\":null,\"uncaught\":[]}\n";
  if (write(STDOUT_FILENO, line, sizeof line - 1) < 0) _exit(71);
  _exit(70);
}

void sim_report_crashes(void) {
  int signals[] = {SIGILL, SIGTRAP, SIGABRT, SIGSEGV, SIGBUS, SIGFPE};
  for (size_t i = 0; i < sizeof signals / sizeof *signals; i++) signal(signals[i], crashed);
}
