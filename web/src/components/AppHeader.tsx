import React from 'react';
import {
  Activity,
  Archive,
  ArrowLeft,
  Bot,
  LayoutDashboard,
  LogOut,
  ScrollText,
  Settings as SettingsIcon,
  Users,
} from 'lucide-react';
import type { SessionUser } from '../dto';
import { names } from '../brand';
import { AppRail, type SuiteApp } from './AppRail';
import { LicenseFooter, UserBlock, userDisplayName, userRoleLabel } from './LicenseFooter';

interface AppHeaderProps {
  appName: string;
  appVersion?: string;
  activeTab: string;
  onTabChange: (tab: string) => void;
  user: SessionUser | null;
  suiteApps?: ReadonlyArray<SuiteApp>;
  onLogout: () => void;
}

const memberSettingsItems = [
  { id: 'settings', label: 'Preferences', icon: SettingsIcon },
];

const adminSettingsItems = [
  { id: 'settings', label: 'Settings & DB', icon: SettingsIcon },
  { id: 'dashboard', label: 'Overview', icon: LayoutDashboard },
  { id: 'health', label: 'Health', icon: Activity },
  { id: 'audit', label: 'Audit', icon: ScrollText },
  { id: 'scim', label: 'Directory & SCIM', icon: Users },
  { id: 'agents', label: 'Bots & Agents', icon: Bot },
  { id: 'backup', label: 'Backup & recovery', icon: Archive },
];

// Admin pages are refused server-side for non-admins; navigation only mirrors that.
export function navItemsFor(role: string) {
  return role === 'admin' ? adminSettingsItems : memberSettingsItems;
}

export const AppHeader: React.FC<AppHeaderProps> = ({
  appName,
  appVersion,
  activeTab,
  onTabChange,
  user,
  suiteApps = [],
  onLogout,
}) => {
  const navItems = navItemsFor(user?.role ?? '');
  const actions = (
    <>
      <button
        type="button"
        className="ky-icon-button"
        onClick={() => onTabChange('chat')}
        title="Close settings"
        aria-label="Settings"
        aria-current="page"
      >
        <SettingsIcon size={16} aria-hidden="true" />
      </button>
      <button
        type="button"
        className="ky-icon-button"
        onClick={onLogout}
        title="Sign out"
        aria-label="Sign out"
      >
        <LogOut size={16} aria-hidden="true" />
      </button>
    </>
  );

  return (
    <header className="ky-sidebar">
      <div className="ky-mobile-head">
        <div className="ky-brand app-brand">
          <img src="/app-icon.png" width={28} height={28} alt="" />
          <span>{appName || names.chat}</span>
        </div>
        {user && <div className="ky-mobile-actions">{actions}</div>}
      </div>

      <button
        type="button"
        className="ky-nav-item app-back-chat"
        onClick={() => onTabChange('chat')}
      >
        <ArrowLeft size={16} aria-hidden="true" />
        <span>Back to Chat</span>
      </button>

      <nav className="ky-nav" aria-label="Settings and administration">
        {navItems.map((item) => {
          const Icon = item.icon;
          const active = activeTab === item.id;
          return (
            <button
              key={item.id}
              type="button"
              onClick={() => onTabChange(item.id)}
              className="ky-nav-item"
              aria-current={active ? 'page' : undefined}
            >
              <Icon size={16} aria-hidden="true" />
              <span>{item.label}</span>
            </button>
          );
        })}
      </nav>

      <div className="ky-sidebar-foot">
        <AppRail apps={suiteApps} />
        {user && (
          <UserBlock
            name={userDisplayName(user)}
            role={userRoleLabel(user.role)}
            actions={actions}
          />
        )}
        <LicenseFooter version={appVersion} />
      </div>
    </header>
  );
};
