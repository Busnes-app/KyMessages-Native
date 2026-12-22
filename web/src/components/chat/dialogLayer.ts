import { createContext } from 'react';

/** Where chat dialogs mount (null: body) and whether that layer is hidden. App mounts them
 * inside the signed-in views, so a dialog open when the app turns unavailable is hidden with
 * them; while hidden, a dialog is not modal, so it neither traps focus nor makes the
 * "temporarily unavailable" notice inert. */
export const DialogLayer = createContext<{ container: HTMLElement | null; hidden: boolean }>({ container: null, hidden: false });
