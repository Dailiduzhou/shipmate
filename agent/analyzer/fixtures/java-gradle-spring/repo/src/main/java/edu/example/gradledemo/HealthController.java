package edu.example.gradledemo;

import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.RestController;

@RestController
public class HealthController {
    @GetMapping("/livez")
    public String livez() {
        return "ok";
    }
}
