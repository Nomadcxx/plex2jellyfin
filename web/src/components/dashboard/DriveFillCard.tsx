'use client';

import Link from 'next/link';
import { HardDrive } from 'lucide-react';
import { usePlacementDrives } from '@/hooks/usePlacement';
import { PlacementDrive } from '@/lib/api/client';
import { cn } from '@/lib/utils';

export function driveState(drive: PlacementDrive): 'ok' | 'over' | 'unavailable' {
  if (!drive.available) return 'unavailable';
  return drive.over_high_water ? 'over' : 'ok';
}

const barColor = {
  ok: 'bg-terminal-cyan',
  over: 'bg-terminal-amber',
  unavailable: 'bg-rose-500',
};

export function DriveFillBar({ drive }: { drive: PlacementDrive }) {
  const state = driveState(drive);
  const fill = state === 'unavailable' ? 100 : Math.min(100, Math.max(0, drive.fill_percent));
  return (
    <div
      role="progressbar"
      aria-label={drive.mount}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={Math.round(drive.fill_percent)}
      data-state={state}
      className="h-2 w-full overflow-hidden rounded-full bg-zinc-800"
    >
      <div className={cn('h-full rounded-full', barColor[state])} style={{ width: `${fill}%` }} />
    </div>
  );
}

export function DriveFillCard() {
  const { data } = usePlacementDrives();
  if (!data || data.drives.length === 0) return null;

  return (
    <div className="vision-card p-6">
      <div className="mb-4 flex items-center justify-between">
        <div className="flex items-center gap-2">
          <HardDrive className="h-5 w-5 text-terminal-amber" />
          <h2 className="text-lg font-semibold">Drive fill</h2>
        </div>
        <Link href="/settings/placement" className="text-sm text-zinc-400 hover:text-zinc-200">
          Placement settings
        </Link>
      </div>
      <ul className="space-y-3">
        {data.drives.map((drive) => (
          <li key={`${drive.device}-${drive.mount}`} className="space-y-1">
            <div className="flex items-center justify-between text-sm">
              <span className="font-mono text-zinc-300">{drive.mount}</span>
              <span className="tabular-nums text-zinc-400">
                {drive.available ? `${Math.round(drive.fill_percent)}%` : 'unavailable'}
              </span>
            </div>
            <DriveFillBar drive={drive} />
          </li>
        ))}
      </ul>
      <p className="mt-3 text-xs text-zinc-500">High-water mark {data.high_water_percent}%</p>
    </div>
  );
}
