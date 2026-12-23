<template>
  <main class="ev-page">
    <header class="ev-wrap ev-top">
      <h1>Ways to use Evener</h1>
      <p class="ev-lead">
        Your sessions run on your machines. You can work with them from a browser, an iPhone or a script,
        or write your own client.
      </p>
    </header>

    <section class="ev-wrap ev-idea">
      <h2 id="browser-workspace">Browser</h2>
      <div class="ev-prose">
        <p>
          The main way to use Evener, on a computer, tablet or phone. The hub serves it, so there's
          nothing else to install. Open sessions side by side, read files next to the conversation, and change settings for every connected machine.
        </p>
        <p><a href="/try.html">Try the demo</a> <a href="/docs/daily-work.html">Daily work</a></p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="iphone-client">iPhone</h2>
      <div class="ev-prose">
        <p>
          A native Swift app for iOS 27.1 and later. It lists what needs you, lets you answer questions
          and approvals, and keeps recent conversations readable offline. It can notify you through
          Background App Refresh, with no push server in between, so timing is up to iOS.
        </p>
        <p>
          It isn't in the App Store. For now you build it from source on a Mac, or use a build your
          organization gives you.
        </p>
        <p><a href="/docs/native-app.html">Build and connect the app</a></p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="cli">Command line</h2>
      <div class="ev-prose">
        <p>
          The same <code>evener</code> program runs a single task and exits, which suits scripts and CI. It
          doesn't need the hub, and you can resume a run later.
        </p>
        <pre class="ev-output"><samp>evener --model provider/model --sandbox read-only "Summarize what changed since the last tag"</samp></pre>
        <p><a href="/docs/automation.html">Automate a task</a> <a href="/docs/cli.html">All the options</a></p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="playdate-client">Playdate</h2>
      <div class="ev-prose">
        <p>
          A separate C client for the Playdate handheld pairs with your hub, reads conversations and
          sends dictated replies.
        </p>
        <p><a href="https://github.com/prime-radiant-inc/evener-client-playdate">evener-client-playdate</a></p>
      </div>
    </section>

    <section class="ev-wrap ev-idea">
      <h2 id="build-your-own">Your own</h2>
      <div class="ev-prose">
        <p>
          The browser, iPhone and Playdate clients all talk to the hub over a documented protocol, AppWire. There's a TypeScript
          client to start from.
        </p>
        <p><a href="/docs/integrations.html">Build an integration</a> <a href="/docs/reference/appwire.html">AppWire reference</a></p>
      </div>
    </section>
  </main>
</template>
