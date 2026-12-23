<script setup>
import { onBeforeUnmount, ref } from "vue";

const props = defineProps({
  command: { type: String, required: true },
  prompt: { type: Boolean, default: true },
});

const copied = ref(false);
let reset;
async function copy() {
  try {
    await navigator.clipboard.writeText(props.command);
  } catch {
    // Without clipboard access the text itself is still selectable.
    return;
  }
  copied.value = true;
  clearTimeout(reset);
  reset = setTimeout(() => (copied.value = false), 2000);
}
onBeforeUnmount(() => clearTimeout(reset));
</script>

<template>
  <div class="ev-command" :class="{ 'ev-command-prose': !prompt }">
    <code :class="{ 'ev-command-prompt': prompt }">{{ command }}</code>
    <button type="button" class="ev-copy" @click="copy">
      <span aria-live="polite">{{ copied ? "Copied" : "Copy" }}</span>
    </button>
  </div>
</template>
