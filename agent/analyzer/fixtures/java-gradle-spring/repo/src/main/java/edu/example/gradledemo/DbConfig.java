package edu.example.gradledemo;

public final class DbConfig {
    private DbConfig() {}

    static String url() {
        return System.getenv("JDBC_DATABASE_URL");
    }
}
