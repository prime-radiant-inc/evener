<script setup>
import { onMounted, ref, watch } from "vue";
import { useData } from "vitepress";

const { isDark } = useData();
const frame = ref(null);
const src = ref();
const theme = () => (isDark.value ? "dark" : "light");

// The theme is only known in the browser, so the address waits for mount.
onMounted(() => (src.value = `/demo/index.html?theme=${theme()}`));
watch(isDark, () =>
  frame.value?.contentWindow?.postMessage({ evenerDemoTheme: theme() }, window.location.origin),
);
defineExpose({ focus: () => frame.value?.focus() });
</script>

<template>
  <iframe ref="frame" class="ev-demo-frame" :src="src" title="Evener demo workspace"></iframe>
</template>
