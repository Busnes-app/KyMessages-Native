# Legacy call key fixtures (rotation v2 §5.4)

`callE2EE.ts`, `frameCrypto.ts` and `sfuE2EE.ts` are byte-for-byte copies of
`web/src/rtc/` at KyMessages-Native `47a4f16` (web 0.4.3), the last revision before call key
rotation v2. Tests import them as the "old client" in interop proofs only; production code never
does. The "§5.4 legacy fixtures" block in `../rtc/callInterop.test.ts` fails if any copy stops
matching its git blob at that commit. `workers.ts`
is a shim so the copies' imports resolve unchanged. Do not edit the copies.
