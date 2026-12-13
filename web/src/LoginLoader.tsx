import animated from "./login-loader.svg?inline";
import still from "./login-still.svg?inline";

export function LoginLoader() {
  return (
    <div role="status" style={{ display: "grid", placeItems: "center", minHeight: "100dvh" }}>
      <picture>
        <source media="(prefers-reduced-motion: reduce)" srcSet={still} />
        <img src={animated} width={64} height={64} alt="" style={{ display: "block" }} />
      </picture>
      <span style={{ position: "absolute", clipPath: "inset(50%)" }}>Loading…</span>
    </div>
  );
}
