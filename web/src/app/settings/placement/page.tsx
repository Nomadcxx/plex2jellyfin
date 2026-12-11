'use client';

import { useEffect, useState } from 'react';
import { Loader2, Save } from 'lucide-react';
import { toast } from 'sonner';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Input } from '@/components/ui/input';
import { Switch } from '@/components/ui/switch';
import { DriveFillBar } from '@/components/dashboard/DriveFillCard';
import { SubsystemReloadStatus } from '@/components/settings/SubsystemReloadStatus';
import { useSettingsSection, useUpdateSettingsSection } from '@/hooks/useSettings';
import { usePlacementDrives } from '@/hooks/usePlacement';
import { PlacementChoice, PlacementDrive, PlacementPolicy } from '@/lib/api/client';
import { placementPolicies } from '@/lib/placement';
import { formatBytes } from '@/lib/utils';

type PlacementDraft = {
  policy: PlacementPolicy;
  high_water_percent: number;
  group_franchises: boolean;
  no_new_content: string[];
};

const defaults: PlacementDraft = { policy: 'even_fill', high_water_percent: 92, group_franchises: true, no_new_content: [] };

function trimSlash(path: string) {
  return path.length > 1 ? path.replace(/\/+$/, '') : path;
}

function within(path: string, entry: string) {
  const p = trimSlash(path);
  const e = trimSlash(entry);
  return p === e || p.startsWith(`${e}/`);
}

function driveFlagged(drive: PlacementDrive, entries: string[]) {
  return drive.roots.length > 0 && drive.roots.every((root) => entries.some((entry) => within(root.path, entry)));
}

export default function PlacementSettingsPage() {
  const settings = useSettingsSection('placement');
  const update = useUpdateSettingsSection('placement');
  const drives = usePlacementDrives();
  const [draft, setDraft] = useState<PlacementDraft>(defaults);

  useEffect(() => {
    if (settings.data) setDraft({ ...defaults, ...(settings.data as Partial<PlacementDraft>) });
  }, [settings.data]);

  const setFlag = (mount: string, on: boolean) => {
    setDraft((current) => {
      const kept = current.no_new_content.filter((entry) => !within(entry, mount));
      return { ...current, no_new_content: on ? [...kept, mount] : kept };
    });
  };

  const submit = () => {
    update.mutate(draft, {
      onSuccess: (result) => {
        if (result.reload.ok) toast.success('Placement saved');
        else toast.error('Daemon reload failed; previous config restored');
      },
      onError: () => toast.error('Failed to save placement settings'),
    });
  };

  return (
    <div className="space-y-6">
      <div>
        <h1 className="text-2xl font-semibold">Placement</h1>
        <p className="mt-1 text-sm text-zinc-400">
          Which drive receives new movies and new shows. Existing shows always stay on their drive.
        </p>
      </div>

      <Card>
        <CardHeader>
          <CardTitle>Policy</CardTitle>
          <CardDescription>Applies to new movies and new shows only.</CardDescription>
        </CardHeader>
        <CardContent className="space-y-5">
          {settings.isLoading ? (
            <div className="flex items-center gap-2 text-sm text-zinc-400">
              <Loader2 className="h-4 w-4 animate-spin" />
              Loading settings
            </div>
          ) : (
            <>
              <fieldset className="space-y-2">
                <legend className="sr-only">Placement policy</legend>
                {placementPolicies.map((option) => (
                  <label key={option.value} className="flex cursor-pointer items-start gap-3 rounded-md border border-zinc-800 p-3 text-sm hover:border-zinc-700">
                    <input
                      type="radio"
                      name="placement-policy"
                      value={option.value}
                      checked={draft.policy === option.value}
                      onChange={() => setDraft((current) => ({ ...current, policy: option.value }))}
                      aria-label={option.label}
                      className="mt-1 accent-terminal-cyan"
                    />
                    <span>
                      <span className="font-medium text-zinc-200">{option.label}</span>
                      <span className="block text-zinc-400">{option.description}</span>
                    </span>
                  </label>
                ))}
              </fieldset>

              <div className="grid gap-4 md:grid-cols-2">
                <label className="space-y-2 text-sm">
                  <span className="font-medium text-zinc-300">High-water mark (%)</span>
                  <Input
                    type="number"
                    min={50}
                    max={99}
                    value={draft.high_water_percent}
                    onChange={(event) => setDraft((current) => ({ ...current, high_water_percent: Number(event.target.value) }))}
                  />
                  <span className="block text-xs text-zinc-500">Drives above this get no new movies or shows.</span>
                </label>
                <div className="space-y-2 text-sm">
                  <span className="font-medium text-zinc-300">Group franchises</span>
                  <div className="flex items-center gap-2 pt-1">
                    <Switch
                      aria-label="Group franchises"
                      checked={draft.group_franchises}
                      onCheckedChange={(checked) => setDraft((current) => ({ ...current, group_franchises: checked }))}
                    />
                    <span className="text-xs text-zinc-500">Put a new film next to related films when that drive is close enough.</span>
                  </div>
                </div>
              </div>
            </>
          )}
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>Drives</CardTitle>
          <CardDescription>Fill levels as reported by the filesystem. Flag a drive to keep new content off it.</CardDescription>
        </CardHeader>
        <CardContent>
          {drives.isLoading ? (
            <div className="flex items-center gap-2 text-sm text-zinc-400">
              <Loader2 className="h-4 w-4 animate-spin" />
              Reading drives
            </div>
          ) : drives.isError ? (
            <p className="text-sm text-rose-300">Could not read drives: {(drives.error as Error)?.message}</p>
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full text-sm">
                <thead className="text-left text-xs uppercase tracking-wide text-zinc-500">
                  <tr>
                    <th className="pb-2 pr-4 font-medium">Drive</th>
                    <th className="pb-2 pr-4 font-medium">Size</th>
                    <th className="pb-2 pr-4 font-medium">Fill</th>
                    <th className="pb-2 pr-4 font-medium">Roots</th>
                    <th className="pb-2 font-medium">No new content</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-zinc-800">
                  {drives.data?.drives.map((drive) => (
                    <tr key={`${drive.device}-${drive.mount}`} className="align-top">
                      <td className="py-3 pr-4">
                        <span className="font-mono text-zinc-200">{drive.mount}</span>
                        {drive.over_high_water && (
                          <Badge variant="warning" className="ml-2">over high-water</Badge>
                        )}
                        {!drive.available && <span className="mt-1 block text-xs text-rose-300">{drive.error}</span>}
                      </td>
                      <td className="whitespace-nowrap py-3 pr-4 tabular-nums text-zinc-400">{drive.available ? formatBytes(drive.total_bytes) : '—'}</td>
                      <td className="w-48 py-3 pr-4">
                        <DriveFillBar drive={drive} />
                        <span className="mt-1 block text-xs tabular-nums text-zinc-400">
                          {drive.available ? `${drive.fill_percent.toFixed(1)}%` : 'unavailable'}
                        </span>
                      </td>
                      <td className="py-3 pr-4 font-mono text-xs text-zinc-400">
                        {drive.roots.map((root) => (
                          <div key={root.path}>{root.path}</div>
                        ))}
                      </td>
                      <td className="py-3">
                        <Switch
                          aria-label={`No new content on ${drive.mount}`}
                          checked={driveFlagged(drive, draft.no_new_content)}
                          onCheckedChange={(checked) => setFlag(drive.mount, checked)}
                        />
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>Next placement</CardTitle>
          <CardDescription>Where the next movie and show would go under the saved settings, using live numbers.</CardDescription>
        </CardHeader>
        <CardContent className="space-y-3 text-sm">
          <NextPlacement label="Next movie" choice={drives.data?.next.movie} error={drives.data?.next.movie_error} />
          <NextPlacement label="Next show" choice={drives.data?.next.show} error={drives.data?.next.show_error} />
        </CardContent>
      </Card>

      <SubsystemReloadStatus result={update.data} />

      <Button onClick={submit} disabled={update.isPending || settings.isLoading}>
        {update.isPending ? <Loader2 className="mr-2 h-4 w-4 animate-spin" /> : <Save className="mr-2 h-4 w-4" />}
        Save
      </Button>
    </div>
  );
}

function NextPlacement({ label, choice, error }: { label: string; choice?: PlacementChoice | null; error?: string }) {
  return (
    <div>
      <span className="font-medium text-zinc-300">{label}</span>
      {choice ? (
        <>
          <span className="ml-2 font-mono text-zinc-200">{choice.library}</span>
          <span className="block font-mono text-xs text-zinc-500">{choice.reason}</span>
        </>
      ) : (
        <span className="block text-xs text-rose-300">{error || 'No libraries configured'}</span>
      )}
    </div>
  );
}
