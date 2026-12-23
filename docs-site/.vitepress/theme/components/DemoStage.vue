<script setup>
import { nextTick, ref } from "vue";
import DemoFrame from "./DemoFrame.vue";
import Still from "./Still.vue";

const running = ref(false);
const frame = ref(null);

// Below this width the workspace needs the whole screen, so the link is followed.
const FITS_INLINE = "(min-width: 760px)";
async function start(event) {
  if (event.metaKey || event.ctrlKey || event.shiftKey || !window.matchMedia(FITS_INLINE).matches) return;
  event.preventDefault();
  running.value = true;
  await nextTick();
  frame.value?.focus();
}
</script>

<template>
  <!-- vp-raw: VitePress's router otherwise follows the link before start() can keep it here. -->
  <figure class="ev-demo vp-raw" data-testid="demo">
    <figcaption>
      <a v-if="!running" class="ev-button" href="/try.html" @click="start">Try it: answer this agent</a>
      <span>
        This is Evener's own browser workspace with a scripted project in it. No model is on the other
        end, and nothing you type leaves the page.
      </span>
    </figcaption>
    <div class="ev-demo-stage">
      <DemoFrame v-if="running" ref="frame" />
      <a v-else class="ev-demo-poster" href="/try.html" tabindex="-1" aria-hidden="true" @click="start">
        <span class="ev-wide"><Still name="workspace" :width="1160" :height="700" priority /></span>
        <span class="ev-narrow"><Still name="phone" :width="390" :height="700" priority /></span>
      </a>
    </div>
  </figure>
</template>
