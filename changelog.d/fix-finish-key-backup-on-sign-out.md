Fixed

- **Web: sign-out first saves message keys that wait for the key backup and asks about unsent messages.** Keys that wait for your key backup are sent there before this browser's copy is deleted. If that does not work within a few seconds, or if messages have not been sent, Chat asks whether to stay signed in or sign out anyway. A sign-out by the server or in another tab is as immediate as before. On hosted servers, a message sent right after opening Chat waits until this browser is verified instead of failing.
