<script setup>
import { nextTick, ref } from "vue";
import DemoFrame from "./DemoFrame.vue";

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
  <figure class="ev-demo" data-testid="demo">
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
        <img class="ev-light ev-wide" src="/stills/workspace-light.png" width="1160" height="700" loading="lazy" alt="" />
        <img class="ev-dark ev-wide" src="/stills/workspace-dark.png" width="1160" height="700" loading="lazy" alt="" />
        <img class="ev-light ev-narrow" src="/stills/phone-light.png" width="390" height="700" loading="lazy" alt="" />
        <img class="ev-dark ev-narrow" src="/stills/phone-dark.png" width="390" height="700" loading="lazy" alt="" />
      </a>
    </div>
  </figure>
</template>
