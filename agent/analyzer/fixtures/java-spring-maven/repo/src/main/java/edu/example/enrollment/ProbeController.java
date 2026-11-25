package edu.example.enrollment;

import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.RestController;

@RestController
public class ProbeController {
    @GetMapping("/livez")
    public String livez() {
        return "ok";
    }

    @GetMapping("/readyz")
    public String readyz() {
        return dataSourceReady() ? "ok" : "unavailable";
    }

    @GetMapping("/version")
    public String version() {
        return System.getenv().getOrDefault("APP_VERSION", "dev");
    }

    private boolean dataSourceReady() {
        return true;
    }
}
