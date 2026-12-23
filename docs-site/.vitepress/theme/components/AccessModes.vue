<template>
  <dl class="ev-modes">
    <div>
      <dt>Full access</dt>
      <dd>The default. No sandbox, so the agent can do anything your account can.</dd>
    </div>
    <div>
      <dt>Read-only</dt>
      <dd>Reads files and runs commands, but can't change the project. Use it for reviews and questions.</dd>
    </div>
    <div>
      <dt>Workspace write</dt>
      <dd>Can also edit the project, temporary files and build caches. Suits most everyday work.</dd>
    </div>
    <div>
      <dt>Restricted</dt>
      <dd>Can edit the project but can't read your other files. For code you don't trust yet.</dd>
    </div>
  </dl>
</template>
