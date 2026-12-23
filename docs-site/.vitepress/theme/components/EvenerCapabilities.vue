<template>
  <main class="ev-page">
    <header class="ev-wrap ev-top">
      <h1>What Evener does</h1>
      <p class="ev-lead">
        The short version of each part, with a link to the guide that covers it properly.
      </p>
    </header>

    <section class="ev-wrap ev-idea">
      <h2 id="follow">Follow and steer</h2>
      <dl class="ev-features">
        <div>
          <dt>Sessions sorted by who has the next move</dt>
          <dd>
            Needs you, Working, Waiting and Idle. A session asks for you when it has a question, wants an
            approval or has failed. <a href="/docs/daily-work.html">Daily work</a>
          </dd>
        </div>
        <div>
          <dt>Steer, queue or stop</dt>
          <dd>
            Correct an agent partway through, line up the next message, or stop it. Completed edits and
            history stay where they are.
          </dd>
        </div>
        <div>
          <dt>Helpers and background jobs</dt>
          <dd>
            An agent can hand parts of the work to other agents and leave long commands running. You can open
            each one and stop it on its own. <a href="/docs/concepts.html">How Evener works</a>
          </dd>
        </div>
        <div>
          <dt>Managers</dt>
          <dd>
            A session started as a Manager can start, watch and direct other sessions, including ones on
            other machines. <a href="/docs/automation.html#manager-sessions">Manager sessions</a>
          </dd>
        </div>
      </dl>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="places">Work in more than one place</h2>
      <dl class="ev-features">
        <div>
          <dt>More than one machine</dt>
          <dd>
            Attach Linux and macOS hosts over SSH. Their files and credentials stay with them, and their
            sessions appear in your list. <a href="/docs/evener-hub-remote-operations.html">Remote hosts</a>
          </dd>
        </div>
        <div>
          <dt>More than one checkout</dt>
          <dd>
            Git worktrees give parallel agents separate copies of the repository. Unfinished work is kept
            for you to look at. <a href="/docs/worktrees.html">Worktrees</a>
          </dd>
        </div>
        <div>
          <dt>More than one kind of agent</dt>
          <dd>
            Run Claude Code, Codex, Pi, OpenCode, Antigravity or anything that speaks the Agent Client
            Protocol. <a href="/docs/external-harnesses.html">Other agents</a>
          </dd>
        </div>
      </dl>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="extend">Teach it your way of working</h2>
      <dl class="ev-features">
        <div>
          <dt>Skills</dt>
          <dd>Written instructions for jobs you do repeatedly, loaded when they're relevant. <a href="/docs/skills.html">Skills</a></dd>
        </div>
        <div>
          <dt>Plugins</dt>
          <dd>Skills, commands, hooks and servers in one package your team can install. <a href="/docs/plugins.html">Plugins</a></dd>
        </div>
        <div>
          <dt>Hooks</dt>
          <dd>Your own commands, run before or after tool calls and at other points in a session. <a href="/docs/hooks.html">Hooks</a></dd>
        </div>
        <div>
          <dt>MCP servers</dt>
          <dd>Tools from other services, with browser sign-in where the server supports it. <a href="/docs/mcp.html">MCP servers</a></dd>
        </div>
        <div>
          <dt>Memory</dt>
          <dd>Notes an agent keeps about a project on that machine, which you can read, edit or turn off. <a href="/docs/memory.html">Memory</a></dd>
        </div>
      </dl>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="automate">Hand off the routine</h2>
      <dl class="ev-features">
        <div>
          <dt>Schedules</dt>
          <dd>Start a session on a cron schedule, in the time zone you choose. <a href="/docs/schedules.html">Schedules</a></dd>
        </div>
        <div>
          <dt>Scripts and CI</dt>
          <dd>
            Run one task from the command line. The answer goes to stdout, progress to stderr.
            <a href="/docs/automation.html">Automation</a>
          </dd>
        </div>
        <div>
          <dt>Code Mode</dt>
          <dd>
            An agent writes JavaScript to call its tools in bulk and sift large results before they reach
            the conversation. <a href="/docs/code-mode.html">Code Mode</a>
          </dd>
        </div>
        <div>
          <dt>HTML previews</dt>
          <dd>Working prototypes, charts and diagrams, shown in an isolated viewer. <a href="/docs/html-previews.html">HTML previews</a></dd>
        </div>
      </dl>
    </section>
  </main>
</template>
