<script setup>
// A picture of the demo, captured by scripts/build-demo.mjs in both themes.
defineProps({
  name: { type: String, required: true },
  width: { type: Number, required: true },
  height: { type: Number, required: true },
  alt: { type: String, default: "" },
});
</script>

<template>
  <img
    v-for="theme in ['light', 'dark']"
    :key="theme"
    :class="`ev-${theme}`"
    :src="`/stills/${name}-${theme}.png`"
    :width="width"
    :height="height"
    :alt="alt"
    loading="lazy"
  />
</template>
