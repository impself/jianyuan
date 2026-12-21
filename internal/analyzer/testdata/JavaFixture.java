package samples;

public class JavaFixture {
    public JavaFixture() {}
    public static void main(String[] args) {}
    public static void main(int[] args) {}

    @java.lang.Deprecated(since = "1")
    void old() {}

    /** @deprecated Use old instead. */
    void documented() {}

    /** A literal mention of @deprecated is not a tag. */
    void ordinary() {}

    static class Nested {
        private static void main(String[] args) {}
    }
}

interface Action { void run(); }
enum State { READY, STOPPED }
record Count(int value) { Count { } }

class Variadic { public static void main(java.lang.String... args) {} }
class Postfix { public static void main(String args[]) {} }
class Matrix { public static void main(String[][] args) {} }
class InstanceMain { public void main(String[] args) {} }
