---
name: building-html-apps
description: Create, edit, display or debug a self-contained interactive HTML app in chat.
user-invocable: true
---
# Build a counter

Use the actual apps directory in your session instructions, not the checkout. Write `counter.html` there with the ordinary file tools. Keep scripts, styles and images inside the document; there is no asset server. Size the page for its container so the same file fits inline, expanded and on a phone.

```html
<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<style>body{margin:1rem}button{color:blue;font:inherit;max-width:100%}</style>
<button type="button">0</button>
<script>const button=document.querySelector('button');button.onclick=()=>{button.textContent=String(Number(button.textContent)+1)}</script>
```

Call `display_html` on that file and keep the returned `snapshot_ref`. If `debug_html` and a compatible browser are available, pass that reference, `viewport: {"width":390,"height":844}`, and this JavaScript body:

```js
const b = await debug.waitFor(() => document.querySelector('button'));
const before = b.textContent;
b.click();
return {before, after: b.textContent};
```

This synthetic click should take the blue snapshot from `0` to `1` in a fresh frame, even if the visible copy already shows `7`. Report what the inspection actually returned. Edit `color:blue` to `color:pink` in the same file and display again. Use the second reference to check pink; the first still identifies blue. After an inspection error, use its evidence to correct the editable file and explicitly display the revision. If capture succeeded but no compatible browser is available, report the snapshot as saved and interaction as unverified.
