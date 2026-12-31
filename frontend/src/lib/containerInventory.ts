import { api, type ContainerPage } from "../api";

// The server cuts a node's containers into pages only when it is given a page
// size; with none it answers with every container. A page of 500 was used where
// the whole list was meant, which left out every container after the 500th.
const EVERY_CONTAINER = 0;

export const wholeInventory = (nodeId: string): Promise<ContainerPage> =>
  api.containersPage(nodeId, { page_size: EVERY_CONTAINER });
