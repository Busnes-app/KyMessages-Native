Fixed

- **Hosted: signing in right after creating an organization works.** Chat could refuse the very first sign-in with "Sign-in didn't finish" because it had not heard of the new organization yet. It now asks KyIdentity at once. If KyIdentity doesn't answer, a page says that the organization is being set up and goes on by itself. Apps get 503 `org_setting_up` with `Retry-After` and start a new sign-in after that time. No migration.
- **Web: "Is this your first time?" comes before the page.** Nobody can write to a new person until they answer, so Chat now asks first. Whoever writes to somebody who hasn't finished setting up Chat is told so by name, and the message waits.
