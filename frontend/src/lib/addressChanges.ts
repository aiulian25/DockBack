// The address changes a restore request carries, as the operator reads them
// before agreeing: exactly what is sent, nothing the page merely remembers.

export interface AddressChangeOptions {
  new_site_address?: string;
  new_upstream_address?: string;
  remap_domain?: boolean;
  remap_from_domain?: string;
  remap_to_domain?: string;
}

export const DOMAIN_PAIR_INCOMPLETE = "Remap domain needs both the current domain and the new one. Fill in both, or untick it.";

/** Whether a domain remap is switched on without both of its domains. */
export function domainPairIncomplete(enabled: boolean, from: string, to: string): boolean {
  return enabled && (from.trim() === "" || to.trim() === "");
}

/** One line per address change a request will make, in the order they are applied. */
export function addressChangesOf(options: AddressChangeOptions): string[] {
  const changes: string[] = [];
  if (options.new_site_address) changes.push(`site address set to ${options.new_site_address}`);
  if (options.new_upstream_address) changes.push(`upstream address set to ${options.new_upstream_address}`);
  if (options.remap_domain) changes.push(`domain ${options.remap_from_domain} rewritten to ${options.remap_to_domain}`);
  return changes;
}
