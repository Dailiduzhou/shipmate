from django.http import JsonResponse


def livez(request):
    return JsonResponse({"status": "ok"})


def version(request):
    return JsonResponse({"app_id": "todo-django", "source_sha": "", "build_id": ""})
