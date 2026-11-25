package edu.example.enrollment;

public final class ShutdownHook {
    private ShutdownHook() {}

    public static void register() {
        Runtime.getRuntime().addShutdownHook(new Thread(ShutdownHook::drainConnections));
    }

    private static void drainConnections() {}
}
