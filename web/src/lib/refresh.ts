type Load = () => Promise<unknown>;

function group() {
  const loads = new Set<Load>();
  return {
    /** Adds a load to the group; the returned function takes it out again. */
    add(load: Load) {
      loads.add(load);
      return () => { loads.delete(load); };
    },
    /** Runs every load and ends when all have finished. Each one reports its own failure. */
    run: () => Promise.allSettled([...loads].map((load) => load())),
  };
}

/** Loads again when Refresh is pressed. */
const refresh = group();
export const onRefresh = refresh.add;
export const refreshAll = refresh.run;

/** Loads again after this page has changed something on the server. */
const changes = group();
export const onServerChange = changes.add;
export const serverChanged = changes.run;
