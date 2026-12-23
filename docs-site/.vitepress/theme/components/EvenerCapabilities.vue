<template>
  <main class="ev-page">
    <header class="ev-wrap ev-top">
      <h1>What Evener does</h1>
      <p class="ev-lead">
        Each name links to its guide.
      </p>
    </header>

    <section class="ev-wrap ev-idea">
      <h2 id="follow">Follow and steer</h2>
      <dl class="ev-features">
        <div>
          <dt><a href="/docs/daily-work.html">Sessions sorted by who has the next move</a></dt>
          <dd>
            Needs you, Working, Waiting and Idle. A session asks for you when it has a question, wants an
            approval or has failed.
          </dd>
        </div>
        <div>
          <dt><a href="/docs/daily-work.html#send-steer-or-stop">Steer, queue or stop</a></dt>
          <dd>
            Correct an agent partway through, line up the next message, or stop it. Completed edits and
            history stay where they are.
          </dd>
        </div>
        <div>
          <dt><a href="/docs/concepts.html">Helpers and background jobs</a></dt>
          <dd>
            An agent can hand parts of the work to other agents and leave long commands running. You can
            open each one and read what it is doing.
          </dd>
        </div>
        <div>
          <dt><a href="/docs/automation.html#manager-sessions">Managers</a></dt>
          <dd>
            A session started as a Manager can start, watch and direct other sessions, including ones on
            other machines.
          </dd>
        </div>
      </dl>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="places">Work in more than one place</h2>
      <dl class="ev-features">
        <div>
          <dt><a href="/docs/evener-hub-remote-operations.html">More than one machine</a></dt>
          <dd>
            Attach x64 Linux and Apple silicon Mac hosts over SSH. Their files and credentials stay with them, and their
            sessions appear in your list.
          </dd>
        </div>
        <div>
          <dt><a href="/docs/worktrees.html">More than one checkout</a></dt>
          <dd>
            Git worktrees can give parallel agents separate copies of the repository. Unfinished work is kept
            for you to look at.
          </dd>
        </div>
        <div>
          <dt><a href="/docs/external-harnesses.html">More than one kind of agent</a></dt>
          <dd>
            Run Claude Code, Codex, Pi, OpenCode, Antigravity or anything that speaks the Agent Client
            Protocol.
          </dd>
        </div>
      </dl>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="extend">Add your team's instructions and tools</h2>
      <dl class="ev-features">
        <div>
          <dt><a href="/docs/skills.html">Skills</a></dt>
          <dd>Written instructions for jobs you do repeatedly, loaded when they're relevant.</dd>
        </div>
        <div>
          <dt><a href="/docs/plugins.html">Plugins</a></dt>
          <dd>Skills, commands, hooks and servers in one package your team can install.</dd>
        </div>
        <div>
          <dt><a href="/docs/hooks.html">Hooks</a></dt>
          <dd>Your own commands, run before or after tool calls and at other points in a session.</dd>
        </div>
        <div>
          <dt><a href="/docs/mcp.html">MCP servers</a></dt>
          <dd>Tools from other services, with browser sign-in where the server supports it.</dd>
        </div>
        <div>
          <dt><a href="/docs/memory.html">Memory</a></dt>
          <dd>Notes an agent keeps about a project on that machine, which you can read, edit or turn off.</dd>
        </div>
      </dl>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="automate">Automate repeated work</h2>
      <dl class="ev-features">
        <div>
          <dt><a href="/docs/schedules.html">Schedules</a></dt>
          <dd>Send an agent a task on a cron schedule, in the time zone you choose.</dd>
        </div>
        <div>
          <dt><a href="/docs/automation.html">Scripts and CI</a></dt>
          <dd>
            Run one task from the command line. The answer goes to stdout, progress to stderr.
          </dd>
        </div>
        <div>
          <dt><a href="/docs/code-mode.html">Code Mode</a></dt>
          <dd>
            From the command line, an agent can write JavaScript to call its tools in bulk and sift large results before they reach
            the conversation.
          </dd>
        </div>
        <div>
          <dt><a href="/docs/html-previews.html">HTML previews</a></dt>
          <dd>Working prototypes, charts and diagrams, shown in an isolated viewer.</dd>
        </div>
      </dl>
    </section>
  </main>
</template>
