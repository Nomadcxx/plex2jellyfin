import type { SetupDraft } from '@/hooks/useSetup';

export type SetupStep = 'media' | 'placement' | 'services' | 'ai' | 'runtime' | 'review';
export type RuntimeKind = 'native' | 'container';
export type ServiceName = 'sonarr' | 'radarr' | 'jellyfin';

/** Where a path sits in the wizard. Seeding roots live inside the draft's
 * `watch` object under their own keys, so the collection name has to carry the
 * policy — otherwise an ordinary root and a seeding root at the same path would
 * share a verification key. */
export type PathCollection = 'watch' | 'seeding' | 'libraries';

export function seedingKey(media: 'tv' | 'movies'): 'seeding_tv' | 'seeding_movies' {
  return media === 'tv' ? 'seeding_tv' : 'seeding_movies';
}

export type WizardChecks = {
  paths: Record<string, boolean>;
  services: Partial<Record<ServiceName, string>>;
  ai?: string;
  jellyfinUnmapped?: string[];
};

type DeepPartial<T> = {
  [P in keyof T]?: T[P] extends Array<infer U>
    ? Array<DeepPartial<U>>
    : T[P] extends object
      ? DeepPartial<T[P]>
      : T[P];
};

export function hydrateDraft(input: DeepPartial<SetupDraft> = {}, runtime: RuntimeKind = 'native'): SetupDraft {
  const source = input as any;
  const permissions = runtime === 'container'
    ? { user: '', group: '', file_mode: '', dir_mode: '' }
    : {
        user: source.runtime?.permissions?.user ?? '',
        group: source.runtime?.permissions?.group ?? '',
        file_mode: source.runtime?.permissions?.file_mode ?? '',
        dir_mode: source.runtime?.permissions?.dir_mode ?? '',
      };

  return {
    watch: {
      tv: [...(source.watch?.tv ?? [])],
      movies: [...(source.watch?.movies ?? [])],
      seeding_tv: [...(source.watch?.seeding_tv ?? [])],
      seeding_movies: [...(source.watch?.seeding_movies ?? [])],
    },
    libraries: {
      tv: [...(source.libraries?.tv ?? [])],
      movies: [...(source.libraries?.movies ?? [])],
    },
    sonarr: service(source.sonarr),
    radarr: service(source.radarr),
    jellyfin: {
      ...service(source.jellyfin),
      path_mappings: [...(source.jellyfin?.path_mappings ?? [])].map((mapping: any) => ({
        jellyfin: mapping.jellyfin ?? '',
        daemon: mapping.daemon ?? '',
      })),
      plugin_install: source.jellyfin?.plugin_install ?? true,
      plugin_restart: source.jellyfin?.plugin_restart ?? false,
      plugin_daemon_url: source.jellyfin?.plugin_daemon_url ?? '',
    },
    ai: {
      enabled: source.ai?.enabled ?? false,
      endpoint: source.ai?.endpoint ?? 'http://localhost:11434',
      primary_model: source.ai?.primary_model ?? '',
      fallback_model: source.ai?.fallback_model ?? '',
    },
    runtime: {
      scan_frequency: source.runtime?.scan_frequency ?? '5m',
      delete_source: source.runtime?.delete_source ?? true,
      verify_checksums: source.runtime?.verify_checksums ?? false,
      permissions,
    },
    placement: {
      policy: source.placement?.policy ?? 'even_fill',
    },
  };
}

export function emptyChecks(): WizardChecks {
  return { paths: {}, services: {} };
}

export function pathCheckKey(collection: PathCollection, media: 'tv' | 'movies', path: string): string {
  return `${collection}:${media}:${path.trim()}`;
}

/** Split a CLI-style path field into individual absolute paths.
 * Accepts commas and newlines; trims whitespace; drops empties. */
export function splitPathInput(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of raw.split(/[,\n]+/)) {
    const path = part.trim();
    if (!path || seen.has(path)) continue;
    seen.add(path);
    out.push(path);
  }
  return out;
}

export function serviceFingerprint(value: { url: string; api_key: string }): string {
  return `${value.url.trim()}\n${value.api_key.trim()}`;
}

export function stepErrors(step: SetupStep, draft: SetupDraft, checks: WizardChecks, runtime: RuntimeKind): string[] {
  if (step === 'review') {
    return (['media', 'services', 'ai', 'runtime'] as SetupStep[]).flatMap((part) => stepErrors(part, draft, checks, runtime));
  }
  if (step === 'media') return mediaErrors(draft, checks);
  // Placement always has a valid preselected policy, so the step can be skipped.
  if (step === 'placement') return [];
  if (step === 'services') return serviceErrors(draft, checks);
  if (step === 'ai') return aiErrors(draft, checks);

  const errors: string[] = [];
  if (!draft.runtime.scan_frequency.trim()) errors.push('Select a scan frequency.');
  if (runtime === 'native') {
    for (const [label, mode] of [
      ['File mode', draft.runtime.permissions.file_mode],
      ['Directory mode', draft.runtime.permissions.dir_mode],
    ] as const) {
      if (mode && !/^0?[0-7]{3}$/.test(mode)) errors.push(`${label} must be an octal mode such as 0644.`);
    }
  }
  return errors;
}

function mediaErrors(draft: SetupDraft, checks: WizardChecks): string[] {
  const errors: string[] = [];
  const pairs = [
    ['TV', 'tv'],
    ['Movies', 'movies'],
  ] as const;
  // Ordinary and seeding roots are both intake: either one pairs with a library.
  const intakeCount = (media: 'tv' | 'movies') => draft.watch[media].length + draft.watch[seedingKey(media)].length;

  if (pairs.every(([, media]) => intakeCount(media) === 0 && draft.libraries[media].length === 0)) {
    errors.push('Configure TV, Movies, or both.');
  }
  for (const [label, media] of pairs) {
    const library = draft.libraries[media];
    if (intakeCount(media) > 0 && library.length === 0) errors.push(`Add a ${label} library path.`);
    if (library.length > 0 && intakeCount(media) === 0) errors.push(`Add a ${label} incoming path.`);
    for (const path of draft.watch[media]) {
      if (!checks.paths[pathCheckKey('watch', media, path)]) errors.push(`Verify incoming path ${path}.`);
    }
    for (const path of draft.watch[seedingKey(media)]) {
      if (!checks.paths[pathCheckKey('seeding', media, path)]) errors.push(`Verify seeding path ${path}.`);
    }
    for (const path of library) {
      if (!checks.paths[pathCheckKey('libraries', media, path)]) errors.push(`Verify library path ${path}.`);
    }
  }
  return errors;
}

function serviceErrors(draft: SetupDraft, checks: WizardChecks): string[] {
  const errors: string[] = [];
  for (const name of ['sonarr', 'radarr', 'jellyfin'] as ServiceName[]) {
    const value = draft[name];
    if (!value.enabled) continue;
    const label = name[0].toUpperCase() + name.slice(1);
    if (!/^https?:\/\//.test(value.url)) errors.push(`${label} needs an HTTP URL.`);
    if (!value.api_key.trim()) errors.push(`${label} needs an API key.`);
    if (checks.services[name] !== serviceFingerprint(value)) errors.push(`Test ${label} with the current values.`);
  }
  for (const mapping of draft.jellyfin.path_mappings) {
    if (!mapping.jellyfin.trim() || !mapping.daemon.trim()) errors.push('Each Jellyfin path mapping needs both paths.');
  }
  if (draft.jellyfin.enabled && (checks.jellyfinUnmapped?.length ?? 0) > 0) {
    errors.push('Map every Jellyfin library root to a P2J path, then Test Jellyfin again.');
  }
  if (draft.jellyfin.enabled && draft.jellyfin.plugin_install) {
    const url = (draft.jellyfin.plugin_daemon_url ?? '').trim();
    if (!/^https?:\/\//.test(url)) {
      errors.push('Companion plugin needs a callback URL reachable from Jellyfin (not localhost in containers).');
    }
  }
  return errors;
}

function aiErrors(draft: SetupDraft, checks: WizardChecks): string[] {
  if (!draft.ai.enabled) return [];
  const errors: string[] = [];
  if (!/^https?:\/\//.test(draft.ai.endpoint)) errors.push('Ollama needs an HTTP endpoint.');
  if (!draft.ai.primary_model.trim()) errors.push('Select a primary model.');
  if (draft.ai.fallback_model && draft.ai.fallback_model === draft.ai.primary_model) errors.push('Fallback model must differ from the primary model.');
  if (checks.ai !== draft.ai.endpoint.trim()) errors.push('Test Ollama with the current endpoint.');
  return errors;
}

function service(value: any): { enabled: boolean; url: string; api_key: string } {
  return {
    enabled: value?.enabled ?? false,
    url: value?.url ?? '',
    api_key: value?.api_key ?? '',
  };
}
