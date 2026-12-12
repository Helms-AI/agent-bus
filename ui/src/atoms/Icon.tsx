export type IconName =
  | 'close'
  | 'menu'
  | 'copy'
  | 'check'
  | 'chevron'
  | 'send'
  | 'search'
  | 'inbox'
  | 'requests'
  | 'timeouts'
  | 'people'
  | 'invite'
  | 'agents'
  | 'records'
  | 'protocol'
  | 'extensions'
  | 'enrollment'
  | 'health'
  | 'theme'
  | 'details';

export interface IconProps {
  readonly name: IconName;
  readonly className?: string;
}

const PATHS: Readonly<Record<IconName, string>> = {
  close: 'M4 4l8 8M12 4l-8 8',
  menu: 'M2 4h12M2 8h12M2 12h12',
  copy: 'M5.5 5.5h7v8h-7zM3.5 10.5h-1v-8h7v1',
  check: 'M3 8.5l3 3 7-7',
  chevron: 'M6 4l4 4-4 4',
  send: 'M2.5 8h10M9 4.5L12.5 8 9 11.5',
  search: 'M7 2.5a4.5 4.5 0 1 0 0 9 4.5 4.5 0 1 0 0-9zM10.5 10.5 14 14',
  inbox: 'M2.5 9.5 4 3.5h8l1.5 6v3h-11zM2.5 9.5h3l1 1.5h3l1-1.5h3',
  requests: 'M3 3.5h10v7H8l-3 2.5v-2.5H3zM8 5.5v2M8 9v.01',
  timeouts: 'M8 2.5a5.5 5.5 0 1 0 0 11 5.5 5.5 0 1 0 0-11zM8 5v3.5l2 1.5',
  people: 'M2 13v-1a4 4 0 0 1 8 0v1M6 2a2.5 2.5 0 1 0 0 5 2.5 2.5 0 1 0 0-5M10 2.5a2.5 2.5 0 0 1 0 4.5M11 9a4 4 0 0 1 3 4',
  invite: 'M1 13v-1a4 4 0 0 1 8 0v1M5 2a2.5 2.5 0 1 0 0 5 2.5 2.5 0 1 0 0-5M12 5v6M9 8h6',
  agents: 'M2.5 2.5h5v5h-5zM8.5 8.5h5v5h-5z',
  records: 'M3 4h10M3 8h10M3 12h6',
  protocol: 'M4 2.5h5.5L12 5v8.5H4zM9.5 2.5V5H12',
  extensions: 'M6 2.5v3M10 2.5v3M4 5.5h8v3a4 4 0 0 1-8 0zM8 12.5v1',
  enrollment: 'M5.5 8a2.5 2.5 0 1 0 0 5 2.5 2.5 0 1 0 0-5zM7.5 8.5 13 3M11 5l1.5 1.5',
  health: 'M2 8h3l1.5-4 3 8L11 8h3',
  theme: 'M8 2.5a5.5 5.5 0 1 0 0 11zM8 2.5a5.5 5.5 0 0 1 0 11',
  details: 'M2.5 2.5h11v11h-11zM10 2.5v11',
};

export function Icon({ name, className }: IconProps) {
  return (
    <svg
      className={className ? `ck-ico ${className}` : 'ck-ico'}
      viewBox="0 0 16 16"
      aria-hidden="true"
      focusable="false"
    >
      <path d={PATHS[name]} />
    </svg>
  );
}
