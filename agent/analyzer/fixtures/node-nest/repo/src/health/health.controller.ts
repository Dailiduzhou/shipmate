import { Controller, Get } from '@nestjs/common';

@Controller('health')
export class HealthController {
  @Get('/livez')
  livez(): string {
    return 'ok';
  }

  @Get('/readyz')
  readyz(): string {
    return databaseReady() ? 'ok' : 'unavailable';
  }
}

function databaseReady(): boolean {
  return true;
}
