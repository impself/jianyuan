// Preloaded with `node --import`: throws from a timer right after the runner
// writes its `ready` frame, i.e. an uncaught exception the runner must fail fast on.
const write = process.stdout.write.bind(process.stdout);

process.stdout.write = new Proxy(process.stdout.write, {
  apply: (_target, _this, args: unknown[]) => {
    const written = Reflect.apply(write, process.stdout, args);
    if (String(args[0]).includes('"type":"ready"')) {
      setTimeout(() => {
        throw new Error("yj-test-crash");
      });
    }
    return written;
  },
});
