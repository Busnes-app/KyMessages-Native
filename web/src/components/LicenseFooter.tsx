import { useRef, type ReactNode } from 'react';
import mitLicenseText from '../mit.txt?raw';
import { brandLine, names, profile } from '../brand';

/** Human role label matching the ky-ui account footer across the suite. */
export function userRoleLabel(role?: string): string {
  if (role === 'admin') return 'Administrator';
  return profile === 'krotri' ? '' : 'Everyday account';
}

/** Name over role, never the same word twice. */
export function userDisplayName(user: { display_name?: string; username: string; role?: string }): string {
  const role = userRoleLabel(user.role);
  const display = (user.display_name || '').trim();
  return display && display !== role ? display : user.username;
}

/** The ky-ui sidebar user block: name over role, then the account's icon buttons. */
export function UserBlock({ name, role, actions }: { name: string; role: string; actions: ReactNode }) {
  return (
    <div className="ky-user">
      <div className="ky-user-copy">
        <p className="ky-user-name">{name}</p>
        {role ? <p className="ky-user-role">{role}</p> : null}
      </div>
      <div className="ky-user-actions">{actions}</div>
    </div>
  );
}

/** The ky-ui licence line and About dialog. `children` render above the line (the phone app rail). */
export function LicenseFooter({ version, className, children }: { version?: string; className?: string; children?: ReactNode }) {
  const ref = useRef<HTMLDialogElement>(null);
  const year = new Date().getFullYear();
  return (
    <footer className={className}>
      {children}
      <button type="button" className="ky-license-link" onClick={() => ref.current?.showModal()}>
        &copy; {year} &middot; MIT License
      </button>
      <dialog
        ref={ref}
        className="ky-about"
        aria-label={`About ${names.chat}`}
        onClick={(event) => {
          if (event.target === ref.current) ref.current.close();
        }}
      >
        <div className="ky-about-head">
          <div>
            <h2 className="ky-about-name">
              {names.chat} {version ? <span className="ky-about-version">v{version}</span> : null}
            </h2>
            <p className="ky-about-meta">{brandLine}</p>
            <p className="ky-about-meta">&copy; {year} &middot; Licensed under the MIT License</p>
          </div>
          <button type="button" className="ky-about-close" onClick={() => ref.current?.close()}>
            Close
          </button>
        </div>
        <textarea className="ky-about-license" readOnly aria-label="MIT License" value={mitLicenseText} />
      </dialog>
    </footer>
  );
}
