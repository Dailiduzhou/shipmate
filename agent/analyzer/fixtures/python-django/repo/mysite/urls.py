from django.urls import path

from todo import views

urlpatterns = [
    path("livez", views.livez, name="livez"),
    path("version", views.version, name="version"),
]
