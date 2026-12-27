// Both desktop views load the live console. Extend its real allocation band with
// the same silhouettes its slot renderer has already chosen from the catalog.
(() => {
  const deck = document.querySelector(".deck");
  const list = document.getElementById("aircraft-list");
  const allocated = document.getElementById("allocated");
  if (!deck || !list || !allocated) return;

  const rules = [
    "#allocated { position:relative; display:flex; align-items:center; justify-content:space-around; overflow:hidden }",
    "#allocated .slot-plane { position:relative; flex:0 1 23px; min-width:0; height:23px; z-index:2; color:var(--button-ink); transform:rotate(62deg) }",
    "#allocated .slot-plane.working { transform:translateX(3px) rotate(90deg) }",
    "#ssd-free { font-size:clamp(1.15rem,2.6vw,1.65rem); word-break:keep-all }",
    "@media (prefers-reduced-motion:no-preference) { #allocated .slot-plane { transition:transform .38s ease } }",
    "body { padding:12px 20px 24px }"
  ];
  const sheet = document.querySelector("style").sheet;
  for (const rule of rules) sheet.insertRule(rule, sheet.cssRules.length);

  function updatePlanes() {
    const rows = Array.from(list.querySelectorAll(".aircraft"));
    const shapes = rows.map(row => row.querySelector("svg.icon"));
    if (shapes.some(shape => !shape)) return;
    // Keep the nodes across status samples so activity changes can transition.
    rows.forEach((row, index) => {
      let plane = allocated.children[index];
      const path = shapes[index].querySelector("path")?.getAttribute("d");
      if (!plane || plane.firstElementChild?.getAttribute("d") !== path) {
        const next = shapes[index].cloneNode(true);
        if (plane) plane.replaceWith(next);
        else allocated.append(next);
        plane = next;
      }
      plane.setAttribute("class", row.querySelector(".beacon.busy") ? "slot-plane working" : "slot-plane");
    });
    while (allocated.children.length > rows.length) allocated.lastElementChild.remove();
  }
  updatePlanes();
  new MutationObserver(updatePlanes).observe(list, {childList:true, subtree:true, attributes:true});
    const guide = document.getElementById("guide-toggle");
    if (guide?.getAttribute("aria-expanded") === "true") guide.click();
    const policy = document.getElementById("splash-policy");
    if (policy && guide) {
      const toggle = document.createElement("button");
      toggle.type = "button";
      toggle.id = "splash-toggle";
      toggle.textContent = "Splash 设置";
      toggle.setAttribute("aria-controls", policy.id);
      toggle.setAttribute("aria-expanded", "false");
      const container = document.createElement("div");
      container.hidden = true;
      policy.before(container);
      container.append(policy);
      toggle.onclick = () => {
        container.hidden = !container.hidden;
        toggle.setAttribute("aria-expanded", String(!container.hidden));
      };
      guide.before(toggle);
      const available = () => { toggle.hidden = policy.hidden; };
      available();
      new MutationObserver(available).observe(policy, {attributes:true, attributeFilter:["hidden"]});
    }
    const catalog = document.getElementById("model-catalog");
    if (catalog) {
      const labelActions = () => {
        for (const card of catalog.querySelectorAll(".model")) {
          const name = card.querySelector("h3")?.textContent;
          for (const button of card.querySelectorAll("button")) {
            button.setAttribute("aria-label", button.textContent.trim() + " · " + name);
          }
        }
      };
      labelActions();
      new MutationObserver(labelActions).observe(catalog, {childList:true});
    }
  webkit.messageHandlers.airfield.postMessage("ready");
})();
