(() => {
  if (self === parent) return;
  const source = new TextDecoder().decode(Uint8Array.from(atob(document.body.dataset.source), (c) => c.charCodeAt(0)));
  const child = document.createElement("iframe");
  child.title = "HTML snapshot";
  child.sandbox = "allow-scripts";
  child.referrerPolicy = "no-referrer";
  const prefix =
    '<!doctype html><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="' +
    document.body.dataset.policy +
    '"><meta name="referrer" content="no-referrer">';
  child.srcdoc = prefix + source;
  document.body.append(child);
})();
