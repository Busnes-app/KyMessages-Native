Fixed

- **Web: a tab that finishes loading after a sign-out goes to the sign-in.** When you signed out in one tab while another was still loading, the second one could make a new, empty encryption store for the account that was just signed out. It now checks the session first, leaves nothing behind and shows the sign-in.
- **The file of a deleted message is deleted again when the storage did not answer.** The server tried only once. It now keeps trying, as it already does for uploads that were never sent. No migration.
- **The administrator role from KyIdentity counts wherever it stands.** Somebody with several KyMessages roles became an administrator only when `admin` came first in the alphabet. In multi-tenant mode it still counts only for the staff organization. It takes effect with that person's next update from KyIdentity, or a "Resync Directory". No migration.
- **Web: the call buttons stay where they are when a room opens.** About half a second after opening a room, two more buttons appeared beside them and moved them to the left, so a click could do nothing or start a video call instead of an audio call. Those buttons are now on the left of the call buttons.
