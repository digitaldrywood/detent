-- +goose Up

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.mark_relationship_page_dirty() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public AS $$
DECLARE organization text; first_id bigint; second_id bigint;
BEGIN
 IF TG_TABLE_NAME='issue_dependencies' THEN
  IF TG_OP='DELETE' THEN organization=OLD.organization_id;first_id=OLD.dependent_issue_id;second_id=OLD.blocker_issue_id;
  ELSE organization=NEW.organization_id;first_id=NEW.dependent_issue_id;second_id=NEW.blocker_issue_id;END IF;
 ELSE
  IF TG_OP='DELETE' THEN organization=OLD.organization_id;first_id=OLD.first_issue_id;second_id=OLD.second_issue_id;
  ELSE organization=NEW.organization_id;first_id=NEW.first_issue_id;second_id=NEW.second_issue_id;END IF;
 END IF;
 INSERT INTO public.native_work_item_page_dirty (organization_id,project_id,work_item_id,record_id,kind)
 SELECT i.organization_id,i.project_id,i.native_id,i.native_id,'relationships' FROM public.issues i WHERE i.organization_id=organization AND i.id IN (first_id,second_id)
 ORDER BY i.project_id COLLATE "C", i.native_id COLLATE "C"
 ON CONFLICT (organization_id,project_id,work_item_id,record_id,kind) DO UPDATE
 SET generation=DEFAULT,source_at=clock_timestamp(),after_type='',after_direction='',after_project='',after_item='',cleaning=false;
 RETURN NULL;
END $$;
-- +goose StatementEnd

-- +goose Down

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.mark_relationship_page_dirty() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public AS $$
DECLARE organization text; first_id bigint; second_id bigint;
BEGIN
 IF TG_TABLE_NAME='issue_dependencies' THEN
  IF TG_OP='DELETE' THEN organization=OLD.organization_id;first_id=OLD.dependent_issue_id;second_id=OLD.blocker_issue_id;
  ELSE organization=NEW.organization_id;first_id=NEW.dependent_issue_id;second_id=NEW.blocker_issue_id;END IF;
 ELSE
  IF TG_OP='DELETE' THEN organization=OLD.organization_id;first_id=OLD.first_issue_id;second_id=OLD.second_issue_id;
  ELSE organization=NEW.organization_id;first_id=NEW.first_issue_id;second_id=NEW.second_issue_id;END IF;
 END IF;
 INSERT INTO public.native_work_item_page_dirty (organization_id,project_id,work_item_id,record_id,kind)
 SELECT i.organization_id,i.project_id,i.native_id,i.native_id,'relationships' FROM public.issues i WHERE i.organization_id=organization AND i.id IN (first_id,second_id)
 ON CONFLICT (organization_id,project_id,work_item_id,record_id,kind) DO UPDATE
 SET generation=DEFAULT,source_at=clock_timestamp(),after_type='',after_direction='',after_project='',after_item='',cleaning=false;
 RETURN NULL;
END $$;
-- +goose StatementEnd
