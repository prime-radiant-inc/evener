<script setup>
import AccessModes from "./AccessModes.vue";
import CopyCommand from "./CopyCommand.vue";
import DemoStage from "./DemoStage.vue";
import Still from "./Still.vue";
import { INSTALL } from "./install.mjs";
</script>

<template>
  <main class="ev-page">
    <section class="ev-wrap ev-hero">
      <h1>A coding agent in your browser, running on your own machines</h1>
      <div class="ev-hero-start">
        <p class="ev-lead">
          Give Evener a task in your project. It reads the code, makes the change and runs the tests. At each
          step it says what it's trying to do, and you can open the step to see the command and its output.
        </p>
        <CopyCommand :command="INSTALL" />
        <p class="ev-fine">
          Free and open source, under the MIT license. For Apple silicon Macs and x64 Linux.
          <a class="ev-nowrap" href="/install.html">Install steps</a>
        </p>
      </div>
    </section>

    <section class="ev-wrap">
      <DemoStage />
    </section>

    <section class="ev-wrap ev-idea">
      <div class="ev-prose">
        <h2>Read what the agent is doing and why</h2>
        <p>
          Each step starts with a line from the agent about what it wants to find out or change. Open the step
          for the command it ran, what the command printed or the edit it made.
        </p>
        <p>
          If the agent is going the wrong way, send a correction. It gets your message when its current step
          finishes. You can also fork the conversation from an earlier message and try something else.
          Forking doesn't undo changes to your files.
        </p>
        <p><a href="/docs/daily-work.html">A day with Evener</a></p>
      </div>
      <figure class="ev-still">
        <span class="ev-wide"><Still name="evidence" :width="716" :height="741" alt="A finished session: the request, a one-line diff in printing.py, the print tests passing, and the agent's summary." /></span>
        <span class="ev-narrow"><Still name="evidence-phone" :width="440" :height="791" alt="A finished session: the request, a one-line diff in printing.py, the print tests passing, and the agent's summary." /></span>
      </figure>
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Choose the model</h2>
      <div class="ev-prose">
        <p>
          Sign in with a ChatGPT/Codex or GitHub Copilot subscription, or use an API key from Anthropic,
          OpenAI, Google, OpenRouter, DeepSeek, xAI, Mistral or Groq. Amazon Bedrock, Azure and models you
          run yourself in Ollama work too. A Claude or Gemini subscription won't work with Evener's agent.
        </p>
        <p><a href="/docs/connecting-a-provider.html">Connect a model</a></p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Give it work that takes hours</h2>
      <div class="ev-prose">
        <p>
          The agent can hand parts of a job to other agents, each with its own conversation, and give them
          a different model or a separate Git checkout. You can open any of them and read along.
        </p>
        <p>
          The agent can leave a long build or test run going while it does something else, then pick up the
          result when the command finishes. If you hit a usage limit in a browser session and the provider
          says when the limit resets, the session waits, then carries on by itself.
        </p>
        <p>
          Closing the tab doesn't stop the agent.
        </p>
        <p><a href="/docs/concepts.html">How Evener works</a></p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Add your own instructions and tools</h2>
      <div class="ev-prose">
        <p>
          Evener reads the <code>AGENTS.md</code> in your repository, and <code>CLAUDE.md</code> when you use
          a Claude model. Write a procedure down once as a skill, and the agent loads it when it's relevant.
          Add hooks to run your own commands before or after the agent's tool calls, and MCP servers to
          connect it to other services. A plugin packages skills, hooks and MCP servers for your team to
          install.
        </p>
        <p>
          Tell the agent to remember a decision, and later sessions in that project can use it. Memory is kept on that
          machine in Markdown files you can read and edit.
        </p>
        <p>
          <a href="/docs/extensions.html">Extend Evener</a>
          <a href="/docs/memory.html">Memory</a>
        </p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Run it where your code is</h2>
      <div class="ev-prose">
        <p>
          Evener starts out on one computer. Add other Apple silicon Macs and x64 Linux machines over SSH
          and use them all from the same browser window. A session on a server keeps going with your laptop
          shut.
        </p>
        <p>
          To use it from your phone, run Evener on a machine that stays on and reach it over your private
          network.
        </p>
        <p>
          There's no Evener account, and your sessions don't pass through a server of ours. Anything the agent
          sends to a hosted model goes to that model's provider.
        </p>
        <p><a href="/docs/evener-hub-remote-operations.html">Add another machine</a></p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Evener's agent has full access unless you sandbox it</h2>
      <div class="ev-prose">
        <p>
          Pick a level when you start a session. The operating system enforces the last three.
        </p>
        <AccessModes />
        <p>
          The network stays on in the three sandboxed levels unless you turn it off. Claude Code, Codex and the other
          agents you run through Evener aren't covered by its sandbox.
        </p>
        <p>
          <a href="/security.html">What Evener protects, and what it doesn't</a>
        </p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Keep using Claude Code and Codex</h2>
      <div class="ev-prose">
        <p>
          Evener can also start Claude Code, Codex, Pi, OpenCode and Antigravity, and keeps their sessions
          beside its own. Those agents use their own sign-ins, models and tools, so some of what's on this page
          applies only to Evener's agent.
        </p>
        <p><a href="/docs/external-harnesses.html">Run another agent in Evener</a></p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Other things Evener does</h2>
      <ul class="ev-index">
        <li><a href="/docs/schedules.html">Schedules</a>: give the agent the same task every weekday at 9, or on any cron schedule.</li>
        <li><a href="/docs/automation.html">Scripts and CI</a>: run a single task from the command line.</li>
        <li><a href="/docs/automation.html#manager-sessions">Managers</a>: start a session as a Manager, and it can start, watch and direct others.</li>
        <li><a href="/docs/worktrees.html">Worktrees</a>: two sessions can work on one repository in separate checkouts.</li>
        <li><a href="/docs/html-previews.html">HTML previews</a>: open a chart or prototype the agent built without leaving the conversation.</li>
        <li><a href="/surfaces.html#iphone-client">iPhone app</a>: follow and answer the agent from your phone. You have to build it from source for now.</li>
      </ul>
    </section>

    <section class="ev-wrap ev-close">
      <h2>Try it on a small bug</h2>
      <p>
        The practice project is a receipt calculator that ignores quantities, so it prints 250 where the
        test expects 750. <a href="/docs/getting-started.html">The first-task guide</a> takes you from
        installing Evener to running that test yourself.
      </p>
      <CopyCommand :command="INSTALL" />
      <p class="ev-fine">You'll need to connect a model, and hosted ones may cost money.</p>
    </section>

    <section class="ev-wrap ev-name">
      <svg viewBox="0 0 360 120" aria-hidden="true">
        <path d="M180 12v26M40 38h280M40 38v22M320 38v22M8 60h64M288 60h64M8 60v48M72 60v48M288 60v48M352 60v48" />
        <circle cx="180" cy="38" r="4" /><circle cx="40" cy="60" r="3" /><circle cx="320" cy="60" r="3" />
      </svg>
      <p>
        An <dfn>evener</dfn> is the bar that connects a team of horses to a wagon and spreads the load
        between them.
      </p>
    </section>
  </main>
</template>
