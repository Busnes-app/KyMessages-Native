import { names } from "./brand";
import animated from "./login-loader.svg?inline";
import still from "./login-still.svg?inline";

export function LoginLoader() {
  return (
    <div role="status" style={{
      display: "grid", placeContent: "center", justifyItems: "center", minHeight: "100dvh",
      textAlign: "center", fontFamily: "var(--ky-font-sans)", color: "var(--ink-muted)",
    }}>
      <picture>
        <source media="(prefers-reduced-motion: reduce)" srcSet={still} />
        <img src={animated} width={64} height={64} alt="" style={{ display: "block" }} />
      </picture>
      <strong style={{ margin: "16px 0 4px", fontSize: 20, lineHeight: "26px", fontWeight: 600, color: "var(--ink-strong)" }}>
        {names.chat}
      </strong>
      <span style={{ fontSize: 14, lineHeight: "20px" }}>Checking your session</span>
    </div>
  );
}
