// KM-2 H3: a safety number two people read to each other to check, out of band, that each holds
// the other's real master key. It is ky-primitives' shared v1 safety number (kt.SafetyNumber,
// through internal/e2eeid's `safetyNumber` call): both sides compute the same 60 digits from
// both pinned master fingerprints, whoever looks; a substituted key on either side changes them.
import { ensurePQC, pqcCall } from '../pqc';

/** The safety number for two master fingerprints (lowercase hex), in either order. */
export async function safetyNumber(own: string, theirs: string): Promise<string> {
  await ensurePQC();
  return pqcCall<string>('safetyNumber', 'kymessages', own, theirs);
}
