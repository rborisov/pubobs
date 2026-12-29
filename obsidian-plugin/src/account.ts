// Switching accounts: send what the current one can, first. No Obsidian imports.

export interface SwitchDeps {
  busy(): boolean;
  /** The linked projects the current account can see. */
  projects(): { id: string; name: string }[];
  /** Syncs a project; returns what it could not do. */
  sync(repoId: string): Promise<string[]>;
  confirm(problems: string[]): Promise<boolean>;
  signIn(): Promise<void>;
  notify(message: string): void;
}

export async function switchAccount(deps: SwitchDeps): Promise<void> {
  if (deps.busy()) {
    deps.notify('A sync is running. Switch when it finishes.');
    return;
  }
  const problems: string[] = [];
  for (const { id, name } of deps.projects()) {
    let found: string[];
    try {
      found = await deps.sync(id);
    } catch (e) {
      found = [e instanceof Error ? e.message : String(e)];
    }
    for (const p of found) problems.push(`${name}: ${p}`);
  }
  if (problems.length > 0 && !(await deps.confirm(problems))) return;
  await deps.signIn();
}
