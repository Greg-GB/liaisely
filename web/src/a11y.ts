// a11y.ts — keyboard access to the page's interactive rows (LIA-645):
// the rows (cards, feed/log/timeline/attention/overview) were plain
// <div>/<tr> elements — mouse-only, and a screen reader sees them as
// unlabeled divs. makeInteractive gives a row what a button has: a
// focus stop (tabindex=0), a role, a name (aria-label), and Enter/Space
// activation. Space is preventDefault'd — activation on a focused row
// must not scroll the page. No DOM of its own: the helper decorates the
// element it is given, so every view module shares one implementation.
//
// The page's design language carries the focus ring: where a row sits
// under a custom :focus-visible rule it picks the page's ring up;
// elsewhere the browser's default outline is the visible indicator
// (the WCAG floor — a focus indicator — holds either way).

export function makeInteractive(
  n: HTMLElement,
  activate: () => void,
  label: string,
): HTMLElement {
  n.tabIndex = 0;
  n.setAttribute("role", "button");
  n.setAttribute("aria-label", label);
  n.addEventListener("keydown", (e) => {
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      activate();
    }
  });
  return n;
}
