import { renderToStaticMarkup } from "react-dom/server";
import { expect, it } from "vitest";
import { LoginLoader } from "./LoginLoader";

it("announces loading and offers a still image before the animated fallback", () => {
  const html = renderToStaticMarkup(<LoginLoader />);
  expect(html).toContain('role="status"');
  expect(html).toContain("Loading…");
  const source = html.match(/<source [^>]+>/)?.[0];
  expect(source).toContain('media="(prefers-reduced-motion: reduce)"');
  expect(source).toContain('srcSet="data:image/svg+xml,');
  expect(source).not.toContain("keyframes");
  expect(html).toMatch(/<img [^>]*src="data:image\/svg\+xml,[^"]*keyframes/);
  expect(html.indexOf("<source")).toBeLessThan(html.indexOf("<img"));
});
