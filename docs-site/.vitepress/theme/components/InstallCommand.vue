<script setup>
import CopyCommand from "./CopyCommand.vue";
import { INSTALL } from "./install.mjs";
</script>

<template>
  <p class="ev-fine">
    This installs the latest tagged release. The guide follows <code>main</code>.
    <a href="/docs/getting-started.html#install-evener">Inspect the script or choose a snapshot</a>.
  </p>
  <CopyCommand :command="INSTALL" />
</template>
