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
      <h1>See which of your coding agents is waiting for you</h1>
      <div class="ev-hero-start">
        <p class="ev-lead">
          Evener runs Claude Code, Codex and its own coding agent on your laptop, your desktop or a
          server you reach over SSH. Every session
          you start goes in one list, with questions and permission requests at the top.
        </p>
        <CopyCommand :command="INSTALL" />
        <p class="ev-fine">
          Free and MIT licensed. For Apple silicon Macs and x64 Linux. At first you can only open it on the
          computer it's installed on.
          <a href="/install.html">Setup steps</a>
        </p>
      </div>
    </section>

    <section class="ev-wrap">
      <DemoStage />
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Agents keep working after you close the tab</h2>
      <div class="ev-prose">
        <p>
          When you come back, everything the agent did while you were away is in the conversation. If
          Evener's own agent hits a usage limit and the provider says when it resets, the session waits,
          then carries on by itself.
        </p>
        <p>
          You can add other Apple silicon Macs and x64 Linux machines over SSH. A session on one of those
          keeps going with your laptop shut. If you want to answer agents from your phone, run Evener on a machine
          that stays on and reach it over your private network.
        </p>
        <p>
          There's no Evener account, and your sessions don't pass through a server of ours. Your browser or
          phone connects straight to your machine.
        </p>
        <p>
          <a href="/docs/concepts.html">How Evener works</a>
          <a href="/docs/evener-hub-remote-operations.html">Add another machine</a>
        </p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <div class="ev-prose">
        <h2>Check the work before you keep it</h2>
        <p>
          The conversation shows the commands an agent ran, what they printed, and its file edits. When an
          agent says the tests pass, open the test run and look.
        </p>
        <p>
          If Evener's own agent is going the wrong way, send a correction and it gets the message when its
          current step finishes. Claude Code and the other agents get it at the end of their turn. With
          Evener's agent you can also fork the conversation from an earlier message and try something
          else. Forking doesn't undo changes to your files.
        </p>
        <p><a href="/docs/daily-work.html">A day with Evener</a></p>
      </div>
      <figure class="ev-still">
        <Still
          name="evidence"
          :width="716"
          :height="584"
          alt="A finished session: the failing print test, a one-line diff in printing.py, the same tests passing, and the agent's summary."
        />
      </figure>
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Use the agents and models you already have</h2>
      <div class="ev-prose">
        <p>
          Claude Code, Codex, Pi, OpenCode and Antigravity keep their own sign-ins, models and tools.
          You start them from Evener, which saves the history and moves a session to the top of the list
          when it asks for permission. If one asks you something in plain text instead, it shows as idle.
        </p>
        <p>
          Evener's own agent works with a ChatGPT/Codex or GitHub Copilot subscription, or an API key from
          Anthropic, OpenAI, Google, OpenRouter, DeepSeek, xAI, Mistral or Groq. Amazon Bedrock, Azure and
          models you run yourself in Ollama work too.
        </p>
        <p>
          <a href="/docs/external-harnesses.html">Run Claude Code or Codex</a>
          <a href="/docs/connecting-a-provider.html">Connect a model</a>
        </p>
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
          The network stays on in those three unless you turn it off. Claude Code, Codex and the other
          agents you run through Evener aren't covered by its sandbox.
        </p>
        <p>
          <a href="/security.html">What Evener protects, and what it doesn't</a>
        </p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2>Other things Evener does</h2>
      <ul class="ev-index">
        <li><a href="/docs/automation.html#manager-sessions">Managers</a>: start a session as a Manager, and it can start, watch and direct others.</li>
        <li><a href="/docs/worktrees.html">Worktrees</a>: two agents can work on one repository in separate checkouts.</li>
        <li><a href="/docs/schedules.html">Schedules</a>: send an agent the same task every weekday at 9, or on any cron schedule.</li>
        <li><a href="/docs/extensions.html">Skills, plugins, hooks and MCP servers</a>: add your team's instructions and tools.</li>
        <li><a href="/docs/html-previews.html">HTML previews</a>: open a chart or prototype the agent built without leaving the conversation.</li>
        <li><a href="/docs/automation.html">Command line</a>: run a single task from a script or CI job.</li>
        <li><a href="/surfaces.html#iphone-client">iPhone app</a>: answer agents from your phone. You have to build it from source for now.</li>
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
      <p class="ev-fine">Evener is free. You'll need to connect a model, and hosted ones may cost money.</p>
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
